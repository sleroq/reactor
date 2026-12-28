package main

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/message/entity"
	"github.com/gotd/td/telegram/message/styling"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/bot"
	"github.com/sleroq/reactor/src/db"
	"github.com/sleroq/reactor/src/monitor"
	"go.uber.org/zap"
)

func TestSourceDeletionEvents(t *testing.T) {
	database, err := db.SetupDBAt(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	dispatcher := tg.NewUpdateDispatcher()
	registerSourceUpdates(dispatcher, []tg.InputPeerChannel{{ChannelID: 10}}, database, cancel)
	for _, chat := range []int64{10, 20} {
		reply := &tg.Message{ID: 2, ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 1}}
		if _, err := db.SaveMessage(reply, chat, database); err != nil {
			t.Fatal(err)
		}
		u := &tg.UpdateDeleteChannelMessages{ChannelID: chat, Messages: []int{2}}
		if err := dispatcher.Handle(ctx, &tg.UpdateShort{Update: u}); err != nil {
			t.Fatal(err)
		}
		replies, err := db.GetReplies(database, chat, 1)
		if err != nil || (len(replies) == 0) != (chat == 10) {
			t.Fatalf("chat %d replies: %+v, %v", chat, replies, err)
		}
	}
}

func setupReplyEdits(t *testing.T) (*sql.DB, func(int64, string)) {
	t.Helper()
	database, err := db.SetupDBAt(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	ctx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(nil) })
	dispatcher := tg.NewUpdateDispatcher()
	registerSourceUpdates(dispatcher, []tg.InputPeerChannel{{ChannelID: 10}}, database, cancel)

	for id := 1; id <= 3; id++ {
		msg := &tg.Message{ID: id, Message: "original", ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: id - 1}}
		if _, err := db.SaveMessage(msg, 10, database); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := database.Exec(`UPDATE rating_queue SET due=unixepoch()+3600`); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveReplyScores(database, []db.ReplyScore{
		{ChatID: 10, MessageID: 2, ParentID: 1, Score: 8},
		{ChatID: 10, MessageID: 3, ParentID: 2, Score: 6},
	}); err != nil {
		t.Fatal(err)
	}

	edit := func(chat int64, body string) {
		t.Helper()
		msg := &tg.Message{ID: 2, PeerID: &tg.PeerChannel{ChannelID: chat}, Message: body}
		if err := dispatcher.Handle(ctx, &tg.UpdateShort{Update: &tg.UpdateEditChannelMessage{Message: msg}}); err != nil {
			t.Fatal(err)
		}
	}
	return database, edit
}

func checkDueMessages(t *testing.T, database *sql.DB, want ...int) []db.Message {
	t.Helper()
	due, err := db.DueRatings(database, 10, time.Now(), time.Unix(0, 0), true)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, msg := range due {
		ids = append(ids, msg.ID)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("due messages: got %v, want %v", ids, want)
	}
	return due
}

func TestSourceEditReratesReplyAndParent(t *testing.T) {
	database, edit := setupReplyEdits(t)
	edit(10, "changed")
	checkDueMessages(t, database, 2, 1)

	msg, err := db.GetMessage(database, 10, 2)
	if err != nil || msg.Body != "changed" || msg.ReplyTo != 1 {
		t.Fatalf("edited reply: %+v, %v", msg, err)
	}
	for _, parent := range []int{1, 2} {
		scores, err := db.GetReplyScoresForParent(database, 10, parent)
		if err != nil || len(scores) != 0 {
			t.Fatalf("stale scores for %d: %v, %v", parent, scores, err)
		}
	}
}

func TestSourceEditIgnoresReplaysAndDeletedReplies(t *testing.T) {
	database, edit := setupReplyEdits(t)
	edit(10, "changed")
	due := checkDueMessages(t, database, 2, 1)

	// Replaying the same edit must not replace the in-flight jobs.
	edit(10, "changed")
	for _, job := range due {
		if err := db.FinishRating(database, job, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	checkDueMessages(t, database)

	if err := db.DeleteMessages(database, 10, []int{2}); err != nil {
		t.Fatal(err)
	}
	edit(10, "late edit")
	checkDueMessages(t, database, 1)
}

func TestQuoteListRestrictedToAdmins(t *testing.T) {
	h := commandHandler{}
	group := &tg.Channel{ID: 10, Megagroup: true}
	for _, sender := range []tg.PeerClass{nil, &tg.PeerUser{UserID: 42}, &tg.PeerChannel{ChannelID: 7}} {
		msg := &tg.Message{FromID: sender, ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 1}}
		for _, command := range []string{"ql", "qla", "qlr"} {
			if got, err := h.quoteListCmd(t.Context(), msg, group, []int64{7}, command); err != nil || len(got) != 0 {
				t.Errorf("%s by %v: got %v, %v", command, sender, got, err)
			}
		}
	}
}

type listTelegram struct{}

func (listTelegram) Invoke(_ context.Context, _ bin.Encoder, output bin.Decoder) error {
	output.(*tg.MessagesMessagesBox).Messages = &tg.MessagesChannelMessages{
		Users: []tg.UserClass{&tg.User{ID: 42, FirstName: "Test", LastName: "Bot", Username: "test_bot", Bot: true}},
		Chats: []tg.ChatClass{
			&tg.Channel{ID: 10, Title: "Group"},
			&tg.Channel{ID: 81, Title: "Новости", Username: "news_feed"},
		},
	}
	return nil
}

func renderListReply(t *testing.T, response []styling.StyledTextOption, wantLink string) string {
	t.Helper()
	var b entity.Builder
	if err := styling.Perform(&b, response...); err != nil {
		t.Fatal(err)
	}
	plain, entities := b.Complete()
	if wantLink != "" {
		if len(entities) < 2 {
			t.Fatalf("missing link: %v", entities)
		}
		link, ok := entities[1].(*tg.MessageEntityTextURL)
		if !ok || link.URL != wantLink {
			t.Fatalf("unexpected link: %v", entities)
		}
	}
	return plain
}

func TestQuoteListCommands(t *testing.T) {
	database, err := db.SetupDBAt(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	h := commandHandler{database: database, bot: bot.New(tg.NewClient(listTelegram{}))}
	group := &tg.Channel{ID: 10, Megagroup: true}
	for i, origin := range []tg.PeerClass{&tg.PeerChannel{ChannelID: 81}, &tg.PeerUser{UserID: 81}, nil} {
		post := &tg.Message{ID: i + 1, FromID: &tg.PeerUser{UserID: 42}, FwdFrom: tg.MessageFwdHeader{FromID: origin}}
		if _, err := db.SaveMessage(post, group.ID, database); err != nil {
			t.Fatal(err)
		}
	}

	admin := &tg.PeerUser{UserID: 7}
	reply := &tg.MessageReplyHeader{ReplyToMsgID: 1}
	msg := &tg.Message{FromID: admin, ReplyTo: reply}
	run := func(text string) string {
		t.Helper()
		response, err := h.quoteListCmd(t.Context(), msg, group, []int64{6, 7}, commandName(text, "bot"))
		if err != nil {
			t.Fatal(err)
		}
		var link string
		if text == "/quotelist" {
			link = "https://t.me/news_feed"
		}
		return renderListReply(t, response, link)
	}
	if got := run("/ql"); got != "Quote list is empty." {
		t.Fatal(got)
	}
	run("/QuoteListAdd@Bot")
	run("/qla")
	for _, id := range []int{0, 2, 3, 4} {
		reply.ReplyToMsgID = id
		run("/qlr")
	}
	msg.ReplyTo = nil
	if got := run("/quotelist"); got != "Quote list\n- Новости  81" {
		t.Fatal(got)
	}
	msg.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: 1}
	run("/qlr")
	if got := run("/ql"); got != "Quote list is empty." {
		t.Fatal(got)
	}
}

func TestIgnoreListRestrictedToAdmins(t *testing.T) {
	h := commandHandler{}
	for _, tc := range []struct {
		megagroup bool
		sender    tg.PeerClass
	}{
		{true, nil},
		{true, &tg.PeerUser{UserID: 42}},
		{true, &tg.PeerChannel{ChannelID: 7}},
		{false, &tg.PeerUser{UserID: 7}},
	} {
		group := &tg.Channel{ID: 10, Megagroup: tc.megagroup}
		for _, cmd := range []string{"il", "ia", "ir"} {
			msg := &tg.Message{FromID: tc.sender, Message: "/" + cmd + " 42"}
			if got, err := h.ignoreListCmd(t.Context(), msg, group, []int64{7}, cmd); err != nil || len(got) != 0 {
				t.Errorf("%s by %v: got %v, %v", cmd, tc.sender, got, err)
			}
		}
	}
}

func setupIgnoreList(t *testing.T) (*sql.DB, func(string, int, string) string) {
	t.Helper()
	database, err := db.SetupDBAt(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	logger := zap.NewNop().Sugar()
	h := commandHandler{
		database: database,
		logger:   logger,
		bot:      bot.New(tg.NewClient(listTelegram{})),
		watcher:  monitor.New(monitor.Options{}, database, nil, logger),
	}
	group := &tg.Channel{ID: 10, Megagroup: true}

	for _, post := range []*tg.Message{
		{ID: 1, Message: "original", FromID: &tg.PeerUser{UserID: 12}},
		{ID: 2, Message: "reply", FromID: &tg.PeerUser{UserID: 42}, ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 1}},
		{ID: 3, FromID: &tg.PeerChannel{ChannelID: 42}},
	} {
		if _, err := db.SaveMessage(post, group.ID, database); err != nil {
			t.Fatal(err)
		}
	}

	reaction := db.Reaction{ChatID: 10, MessageID: 1, UserID: 42, Emoticon: "❤"}
	if err := db.SaveReaction(database, reaction); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveReplyScores(database, []db.ReplyScore{{ChatID: 10, MessageID: 2, ParentID: 1, Score: 8}}); err != nil {
		t.Fatal(err)
	}
	rating := db.Rating{ChatID: 10, MessageID: 1, Category: "text", Score: 11}
	if err := db.SaveRating(database, rating); err != nil {
		t.Fatal(err)
	}

	run := func(text string, replyTo int, wantLink string) string {
		t.Helper()
		msg := &tg.Message{FromID: &tg.PeerUser{UserID: 7}, Message: text}
		if replyTo != 0 {
			msg.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: replyTo}
		}
		response, err := h.ignoreListCmd(t.Context(), msg, group, []int64{7}, commandName(text, "bot"))
		if err != nil {
			t.Fatal(err)
		}
		return renderListReply(t, response, wantLink)
	}
	return database, run
}

func checkIgnoreRating(t *testing.T, database *sql.DB, want int) {
	t.Helper()
	var score int
	err := database.QueryRow(`SELECT lastScore FROM message_ratings WHERE chatId=10 AND messageId=1`).Scan(&score)
	if err != nil || score != want {
		t.Fatalf("parent rating: got %d, %v; want %d", score, err, want)
	}
}

func TestIgnoreListCommands(t *testing.T) {
	database, run := setupIgnoreList(t)
	run("/ir 6791448319", 0, "")
	for _, text := range []string{"/ignore", "/ignore 0", "/ia -42", "/ignore bad", "/ia 42 43"} {
		if got := run(text, 3, ""); !strings.Contains(got, "positive numeric user ID") {
			t.Fatalf("%s: %s", text, got)
		}
	}
	if got := run("/il", 0, ""); got != "Ignore list is empty." {
		t.Fatal(got)
	}

	if got := run("/ignore@Bot", 2, ""); got != "User 42 is now ignored for scoring." {
		t.Fatal(got)
	}
	checkIgnoreRating(t, database, 0)
	if scores, err := db.GetReplyScoresForParent(database, 10, 1); err != nil || len(scores) != 0 {
		t.Fatalf("stale scores: %v, %v", scores, err)
	}
	if got := run("/ignorelist", 0, "https://t.me/test_bot"); got != "Ignore list\n- Test Bot  42" {
		t.Fatal(got)
	}

	if got := run("/unignore 42", 0, ""); got != "User 42 is no longer ignored." {
		t.Fatal(got)
	}
	checkIgnoreRating(t, database, 9)
	run("/ignoreadd 42", 0, "")
	checkIgnoreRating(t, database, 0)
	run("/ignoreremove", 2, "")
	checkIgnoreRating(t, database, 9)
}

func TestCommandName(t *testing.T) {
	tests := map[string]struct {
		text, username, want string
	}{
		"ignore":             {text: "/ignore 42", want: "ia"},
		"ignore add":         {text: "/ignoreadd", want: "ia"},
		"ignore short":       {text: "/IA@bot", username: "bot", want: "ia"},
		"ignore list":        {text: "/ignorelist", want: "il"},
		"ignore list short":  {text: "/il", want: "il"},
		"unignore":           {text: "/unignore", want: "ir"},
		"ignore remove":      {text: "/ignoreremove", want: "ir"},
		"unignore short":     {text: "/ir", want: "ir"},
		"list":               {text: "/quotelist", want: "ql"},
		"add":                {text: "/quotelistadd", want: "qla"},
		"remove":             {text: "/quotelistremove@Bot", username: "bot", want: "qlr"},
		"other quote bot":    {text: "/qla@other", username: "bot"},
		"short":              {text: "/e", want: "e"},
		"short mention":      {text: "/E@Bot", username: "bot", want: "e"},
		"explain":            {text: "/explain", want: "explain"},
		"explain mention":    {text: "/explain@bot", username: "Bot", want: "explain"},
		"wrong mention":      {text: "/e@other", username: "bot"},
		"rating":             {text: "/r", want: "r"},
		"rating bot mention": {text: "/r@ReactorBot", username: "reactorbot", want: "r"},
		"help":               {text: "/help", want: "help"},
		"help bot mention":   {text: "/help@ReactorBot", username: "reactorbot", want: "help"},
		"other bot":          {text: "/help@OtherBot", username: "reactorbot"},
		"unknown":            {text: "/start", username: "reactorbot"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if got := commandName(test.text, test.username); got != test.want {
				t.Errorf("commandName(%q, %q) = %q, want %q", test.text, test.username, got, test.want)
			}
		})
	}
}
