package main

import (
	"context"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/message/entity"
	"github.com/gotd/td/telegram/message/styling"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/bot"
	"github.com/sleroq/reactor/src/db"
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

type quoteListTelegram struct{}

func (quoteListTelegram) Invoke(_ context.Context, _ bin.Encoder, output bin.Decoder) error {
	output.(*tg.MessagesMessagesBox).Messages = &tg.MessagesChannelMessages{Chats: []tg.ChatClass{
		&tg.Channel{ID: 10, Title: "Group"},
		&tg.Channel{ID: 81, Title: "Новости", Username: "news_feed"},
	}}
	return nil
}

func renderQuoteReply(t *testing.T, response []styling.StyledTextOption, wantLink bool) string {
	t.Helper()
	var b entity.Builder
	if err := styling.Perform(&b, response...); err != nil {
		t.Fatal(err)
	}
	plain, entities := b.Complete()
	if wantLink {
		if len(entities) < 2 {
			t.Fatalf("missing link: %v", entities)
		}
		link, ok := entities[1].(*tg.MessageEntityTextURL)
		if !ok || link.URL != "https://t.me/news_feed" {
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
	h := commandHandler{database: database, bot: bot.New(tg.NewClient(quoteListTelegram{}))}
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
		return renderQuoteReply(t, response, text == "/quotelist")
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

func TestCommandName(t *testing.T) {
	tests := map[string]struct {
		text, username, want string
	}{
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
