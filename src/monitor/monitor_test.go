package monitor

import (
	"context"
	"database/sql"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
	"go.uber.org/zap"
)

func TestOpposingStrongestReplies(t *testing.T) {
	replies := []db.Message{
		{ID: 1, UserID: 10, Body: "good"}, {ID: 2, UserID: 11, Body: "bad"},
		{ID: 3, UserID: 11, Body: "weaker"}, {ID: 4, UserID: 12, Body: "discussion"},
	}
	scores := scoreContext{replyScores: map[int]db.ReplyScoreEntry{1: {Score: 12}, 2: {Score: -12}, 3: {Score: 6}, 4: {}}}
	got := rateMessageBreakdown(nil, replies, db.Message{}, time.Time{}, scores)
	want := RatingBreakdown{PositiveReplies: 1, NegativeReplies: 1, RepliesPos: 12, RepliesNeg: -12}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestReactionAndReply(t *testing.T) {
	for _, tc := range []struct {
		emoji, label    string
		score, pos, neg int
	}{
		{"❤", "reject", 9, 0, 0},
		{"👎", "praise_strong", -8, 0, 0},
		{"❤", "praise_strong", 14, 5, 0},
		{"👎", "reject", -14, 0, -6},
		{"👀", "reject", -11, 0, -12},
		{"🤨", "praise_strong", 11, 12, 0},
	} {
		t.Run(tc.emoji+tc.label, func(t *testing.T) {
			reactions := []db.Reaction{{UserID: 1, Emoticon: tc.emoji}}
			replies := []db.Message{{ID: 2, UserID: 1, Body: "reply"}}
			scores := scoreContext{replyScores: map[int]db.ReplyScoreEntry{
				2: {Score: 0, Label: tc.label, Confidence: "high", PromptVersion: 2},
			}}
			got := rateMessageBreakdown(reactions, replies, db.Message{ID: 715332}, time.Time{}, scores)
			if got.Score != tc.score || got.RepliesPos != tc.pos || got.RepliesNeg != tc.neg ||
				(got.PositiveReplies == 1) != (tc.pos > 0) || (got.NegativeReplies == 1) != (tc.neg < 0) {
				t.Fatalf("unexpected combined vote: %+v", got)
			}
		})
	}
}

func TestLegacyMildReplyOverridesFallback(t *testing.T) {
	reply := db.Message{ID: 2, UserID: 1, Body: "+"}
	scores := scoreContext{replyScores: map[int]db.ReplyScoreEntry{2: {Score: -4, PromptVersion: 1}}}
	if points, source, _ := resolveReplyPoints(reply, db.Message{}, scores); points != 0 || source != "model" {
		t.Fatalf("legacy reply = %d (%s)", points, source)
	}
}

func TestReactionBreakdown(t *testing.T) {
	reactions := []db.Reaction{
		{UserID: 1, Emoticon: "🤡"}, {UserID: 2, Emoticon: "💩"}, {UserID: 3, Emoticon: "👎"},
		{UserID: 4, Emoticon: "😢"}, {UserID: 5, Emoticon: "😭"}, {UserID: 6, Emoticon: "🤨"},
		{UserID: 7, Emoticon: "👍"}, {UserID: 7, Emoticon: "👎"},
	}
	scores := scoreContext{contextScores: map[string]db.EmojiScoreEntry{"😭": {Score: -3}}}
	got := rateMessageBreakdown(reactions, nil, db.Message{}, time.Time{}, scores)
	want := RatingBreakdown{
		ReactionsPos: 8, ReactionsNeg: -33,
		CritiqueNeg: -24, SympathyNeg: -8,
		Score: -25,
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

type historyClient struct {
	telegramClient
	page []tg.MessageClass
	sent []int
	fail int
}

func (c *historyClient) GetHistory(context.Context, db.Chat, db.HistoryPage) ([]tg.MessageClass, error) {
	return c.page, nil
}
func (c *historyClient) GetMessagesReactions(_ context.Context, _ db.Chat, messages []db.Message) ([]*tg.UpdateMessageReactions, error) {
	var updates []*tg.UpdateMessageReactions
	for _, msg := range messages {
		updates = append(updates, &tg.UpdateMessageReactions{MsgID: msg.ID, Reactions: tg.MessageReactions{
			Results: []tg.ReactionCount{{Count: 1}}, RecentReactions: []tg.MessagePeerReaction{{PeerID: &tg.PeerUser{UserID: 10}, Reaction: &tg.ReactionEmoji{Emoticon: "👍"}}},
		}})
	}
	return updates, nil
}
func (c *historyClient) GetCustomEmoji(context.Context, []int64) (map[int64]string, error) {
	return nil, nil
}
func (*historyClient) GetCustomEmojiPreview(context.Context, int64) (string, []byte, string, error) {
	return "", nil, "", nil
}
func (c *historyClient) GetMessageText(_ context.Context, _ tg.InputChannel, id int) (string, error) {
	if id == c.fail {
		return "", errors.New("temporary error")
	}
	if id == 3 {
		return "мяу", nil
	}
	return "", nil
}
func (c *historyClient) ForwardMessages(_ context.Context, _ db.Chat, _ tg.InputPeerClass, messages []db.Message, _ []int64, _ bool) ([]int, error) {
	c.sent = append(c.sent, messages[0].ID)
	return nil, nil
}
func testMessage(id int, age time.Duration) *tg.Message {
	return &tg.Message{
		ID: id, Date: int(time.Now().Add(-age).Unix()),
		PeerID: &tg.PeerChannel{ChannelID: 10}, FromID: &tg.PeerUser{UserID: 1}}
}
func newWatcher(t *testing.T, client telegramClient) *Monitor {
	t.Helper()
	database, err := db.SetupDB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := db.SaveChat(&tg.Channel{ID: 10, AccessHash: 1}, database); err != nil {
		t.Fatal(err)
	}
	opts := Options{
		Chats:   Chats{Sources: []tg.InputPeerChannel{{ChannelID: 10}}, Destinations: []tg.InputPeerClass{&tg.InputPeerChannel{ChannelID: 20}}},
		Recover: true, NarrowRange: time.Hour, WideRange: 72 * time.Hour,
		NarrowFrequency: 10 * time.Minute, WideFrequency: 3 * time.Hour,
	}
	return New(opts, database, client, zap.NewNop().Sugar())
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestTailAndBackfillResumeIndependently(t *testing.T) {
	t.Chdir(t.TempDir())
	chat := db.Chat{ID: 10}
	client := &historyClient{page: []tg.MessageClass{testMessage(10000, time.Minute), testMessage(9999, time.Minute)}}
	m := newWatcher(t, client)
	if _, err := db.SaveMessage(testMessage(1, time.Hour), 10, m.db); err != nil {
		t.Fatal(err)
	}
	requireNoError(t, db.InitHistory(m.db, 10, time.Now().Add(-72*time.Hour)))
	requireNoError(t, m.reconcile(t.Context(), chat, false))
	requireNoError(t, m.db.Close())

	m = newWatcher(t, client)
	client.page = []tg.MessageClass{testMessage(10001, time.Second)}
	requireNoError(t, m.reconcile(t.Context(), chat, false))
	p, err := db.NextPage(m.db, 10, true)
	if err != nil || p.Before != 9999 {
		t.Fatalf("lost older page: %+v %v", p, err)
	}
	client.page = []tg.MessageClass{testMessage(9999, time.Hour)}
	if err := m.reconcile(t.Context(), chat, true); err == nil {
		t.Fatal("accepted non-advancing page")
	}
	client.page = []tg.MessageClass{&tg.MessageService{ID: 9998}, &tg.MessageEmpty{ID: 9997}, testMessage(9996, time.Hour)}
	requireNoError(t, m.reconcile(t.Context(), chat, true))
	client.page = nil
	requireNoError(t, m.reconcile(t.Context(), chat, true))
	if _, err := db.NextPage(m.db, 10, true); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("expected completed historical scan")
	}
	for _, id := range []int{1, 9996, 9999, 10000, 10001} {
		if _, err := db.GetMessage(m.db, 10, id); err != nil {
			t.Fatal(id, err)
		}
	}
}

func TestRatingFailureAndEditDoNotSkipRestOfBatch(t *testing.T) {
	t.Chdir(t.TempDir())
	client := &historyClient{fail: 4}
	m := newWatcher(t, client)
	chat := db.Chat{ID: 10}
	for id := 1; id <= 5; id++ {
		age := time.Minute
		if id == 1 {
			age = 90 * time.Hour
		}
		if _, err := db.SaveMessage(testMessage(id, age), 10, m.db); err != nil {
			t.Fatal(err)
		}
	}
	requireNoError(t, db.InitHistory(m.db, 10, time.Now().Add(-m.options.WideRange)))
	requireNoError(t, db.UpdateForwarded(m.db, 10, 5))
	if _, err := m.db.Exec(`UPDATE rating_queue SET due=0`); err != nil {
		t.Fatal(err)
	}
	if err := m.rateDue(t.Context(), chat, true); err == nil {
		t.Fatal("lost rating failure")
	}
	if !slices.Equal(client.sent, []int{2}) {
		t.Fatalf("sent %v", client.sent)
	}
	requireNoError(t, m.db.Close())

	client.fail = 0
	m = newWatcher(t, client)
	requireNoError(t, m.rateDue(t.Context(), chat, true))
	requireNoError(t, m.rateDue(t.Context(), chat, false))
	if !slices.Equal(client.sent, []int{2, 4}) {
		t.Fatalf("sent %v", client.sent)
	}
	var held int
	if err := m.db.QueryRow(`SELECT messageId FROM held_posts`).Scan(&held); err != nil || held != 1 {
		t.Fatalf("held %d %v", held, err)
	}
}

type limitedClient struct {
	historyClient
	ratings, pages int
}

func (c *limitedClient) GetMessagesReactions(context.Context, db.Chat, []db.Message) ([]*tg.UpdateMessageReactions, error) {
	c.ratings++
	return nil, errDeferred
}

func (c *limitedClient) GetHistory(context.Context, db.Chat, db.HistoryPage) ([]tg.MessageClass, error) {
	c.pages++
	return nil, nil
}

func queueLiveAndHistoricalWork(t *testing.T, m *Monitor) {
	t.Helper()
	for id, age := range []time.Duration{time.Minute, 24 * time.Hour} {
		if _, err := db.SaveMessage(testMessage(id+1, age), 10, m.db); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.InitHistory(m.db, 10, time.Now().Add(-m.options.WideRange)); err != nil {
		t.Fatal(err)
	}
	if err := db.AdvancePage(m.db, 10, db.HistoryPage{}, 500, 401); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.Exec("UPDATE rating_queue SET due=unixepoch()-1"); err != nil {
		t.Fatal(err)
	}
}

func TestLiveCooldownPausesBackfillNotHeadPolls(t *testing.T) {
	t.Chdir(t.TempDir())
	client := &limitedClient{}
	m := newWatcher(t, client)
	queueLiveAndHistoricalWork(t, m)

	var limited atomic.Bool
	chats := []db.Chat{{ID: 10}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	checkDeferred := func(_ int64, stats db.WorkStats, throttled bool) {
		if !throttled || stats.LiveDue == 0 {
			t.Error("missing deferred live rating")
		}
		cancel()
	}
	err := m.ratingLoop(ctx, chats, checkDeferred, &limited)
	if !errors.Is(err, context.Canceled) || client.ratings != 1 {
		t.Fatalf("ratings=%d err=%v", client.ratings, err)
	}

	headCtx, stop := context.WithCancel(t.Context())
	defer stop()
	err = m.historyLoop(headCtx, chats, nil, func(int64, bool) { stop() }, &limited)
	if !errors.Is(err, context.Canceled) || client.pages != 1 {
		t.Fatalf("pages=%d err=%v", client.pages, err)
	}
}

func TestPersistentFailureEscalatesPerChat(t *testing.T) {
	m := Monitor{logger: zap.NewNop().Sugar()}
	failures := make(map[int64]int)
	failure := errors.New("no access")
	batch := errors.Join(errDeferred, failure)
	for range 3 {
		if err := m.checkFailure(10, "history", failures, batch); err != nil {
			t.Fatal(err)
		}
		if err := m.checkFailure(20, "history", failures, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.checkFailure(10, "history", failures, failure); !errors.Is(err, failure) {
		t.Fatalf("did not surface persistent error: %v", err)
	}
}

type canceledRecoveryRPC struct{ started chan struct{} }

func (rpc canceledRecoveryRPC) Invoke(ctx context.Context, _ bin.Encoder, _ bin.Decoder) error {
	rpc.started <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}

func TestRecoveryCancelsInFlightTelegramCall(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rpc := canceledRecoveryRPC{started: make(chan struct{}, 2)}
	client := tg.NewClient(rpc)
	m := newWatcher(t, nil)
	finished := make(chan error, 1)
	ratings := make(chan struct{}, 1)
	progress := Progress{Rating: func(int64, db.WorkStats, bool) {
		select {
		case ratings <- struct{}{}:
		default:
		}
	}, History: func(int64, bool) {}}
	go func() { finished <- m.Run(ctx, client, nil, progress) }()
	select {
	case <-rpc.started:
	case <-time.After(time.Second):
		t.Fatal("no request")
	}
	select {
	case <-ratings:
	case <-time.After(time.Second):
		t.Fatal("ratings blocked by history request")
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("ignored cancellation")
	}
}
