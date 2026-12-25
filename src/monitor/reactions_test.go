package monitor

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/classifier"
	"github.com/sleroq/reactor/src/db"
)

func TestSyncPaidReactions(t *testing.T) {
	t.Chdir(t.TempDir())
	// The complete free peer list must not require a pagination RPC.
	m := newWatcher(t, &historyClient{})
	msg := db.Message{ChatID: 10, ID: 7, SentDate: time.Unix(100, 0).UTC()}
	paid := &tg.ReactionPaid{}
	thumb := &tg.ReactionEmoji{Emoticon: "👍"}
	update := tg.MessageReactions{
		Results: []tg.ReactionCount{{Reaction: paid, Count: 15}, {Reaction: thumb, Count: 1}},
		TopReactors: []tg.MessageReactor{
			{PeerID: &tg.PeerUser{UserID: 1}, Count: 8},
			{Anonymous: true, Count: 4},
			{PeerID: &tg.PeerChannel{ChannelID: 3}, Count: 2},
		},
		RecentReactions: []tg.MessagePeerReaction{
			{PeerID: &tg.PeerUser{UserID: 1}, Reaction: thumb},
			{PeerID: &tg.PeerUser{UserID: 2}, Reaction: paid},
		},
	}
	got, _, err := m.syncReactions(t.Context(), update, msg, 1)
	if err != nil || len(got) != 5 {
		t.Fatalf("sync: %+v %v", got, err)
	}
	saved, err := db.GetSavedReactions(m.db, 10, 7)
	if err != nil || len(saved) != 5 {
		t.Fatalf("saved: %+v %v", saved, err)
	}
	want := map[int64]int{1: 8, -1_000_000_000_002: 4, -3: 2, -1_000_000_000_999: 1}
	for _, r := range saved {
		if r.Emoticon == "⭐" && r.PaidStars == want[r.UserID] {
			delete(want, r.UserID)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing stars %v in %+v", want, saved)
	}

	// The same peer also sent a free reaction and positive reply; neither should reduce their paid score.
	b := rateMessageBreakdown(saved, []db.Message{{UserID: 1, Body: "+"}}, msg, time.Time{}, scoreContext{})
	if b.Score != 18+16+14+12 {
		t.Fatalf("paid score: %+v", b)
	}
}

func TestContextReactionCacheAndFallback(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, nil)
	stub := &stubClassifier{model: "test"}
	m.classifier = stub
	reactions := []db.Reaction{{UserID: 1, Emoticon: "😭"}, {UserID: 2, Emoticon: "😭️"}}
	for _, tc := range []struct {
		id   int
		body string
		fail bool
		want int
	}{
		{1, "absurd joke", false, 12}, {2, "job loss", false, -8}, {1, "absurd joke", true, 12}, {3, "  ", false, 4}, {4, "outage", true, 4},
	} {
		stub.fail = tc.fail
		parent := db.Message{ChatID: 10, ID: tc.id, Body: tc.body, WithPhoto: true, FwdFromChannel: 40}
		got, err := m.rateMessage(t.Context(), reactions, parent)
		if err != nil || got.Score != tc.want {
			t.Fatalf("%q: %+v %v; want %d", tc.body, got, err, tc.want)
		}
	}
	var want []classifier.ReactionContextInput
	for _, body := range []string{"absurd joke", "job loss", "outage"} {
		input := classifier.ReactionContextInput{ParentBody: body, Emoticon: "😭", ParentPhoto: true, ParentFwd: true}
		want = append(want, input)
	}
	if !slices.Equal(stub.contextInputs, want) || stub.emojiCalls != 0 {
		t.Fatalf("unexpected calls: %+v", stub)
	}
}

type previewClient struct {
	historyClient
	previews int
}

func (c *previewClient) GetCustomEmojiPreview(context.Context, int64) (string, []byte, string, error) {
	c.previews++
	return "👤", []byte("preview"), "image/webp", nil
}

func (*previewClient) GetCustomEmoji(context.Context, []int64) (map[int64]string, error) {
	return map[int64]string{42: "👤"}, nil
}
func (*previewClient) GetMessageText(context.Context, tg.InputChannel, int) (string, error) {
	return "absurd joke", nil
}
func (*previewClient) GetMessagesReactions(context.Context, db.Chat, []db.Message) ([]*tg.UpdateMessageReactions, error) {
	return []*tg.UpdateMessageReactions{{MsgID: 1, Reactions: tg.MessageReactions{
		Results: []tg.ReactionCount{{Count: 4, Reaction: &tg.ReactionPaid{}}, {Count: 2}},
		RecentReactions: []tg.MessagePeerReaction{
			{PeerID: &tg.PeerUser{UserID: 2}, Reaction: &tg.ReactionCustomEmoji{DocumentID: 42}},
			{PeerID: &tg.PeerUser{UserID: 3}, Reaction: &tg.ReactionEmoji{Emoticon: "😭"}},
		},
	}}}, nil
}

func TestExplainReactionCachesAndOfflineRatings(t *testing.T) {
	t.Chdir(t.TempDir())
	bot := &previewClient{}
	m := newWatcher(t, bot)
	stub := &stubClassifier{model: "test"}
	m.classifier = stub
	msg, err := db.SaveMessage(testMessage(1, 2*time.Hour), 10, m.db)
	if err != nil {
		t.Fatal(err)
	}
	updates, err := bot.GetMessagesReactions(t.Context(), db.Chat{ID: 10}, []db.Message{msg})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.syncReactions(t.Context(), updates[0].Reactions, msg, 1); err != nil {
		t.Fatal(err)
	}
	want := []ReactionExplanation{
		{Emoji: "⭐", PaidStars: 4, Count: 1, Points: 16, Total: 16, Source: "paid"},
		{Emoji: "👤", Custom: true, DocumentID: 42, Count: 1, Points: -7, Total: -7, Source: "custom model", Reason: "mocking clown grin"},
		{Emoji: "😭", Count: 1, Points: 6, Total: 6, Source: "context", Reason: "laughing at absurd joke"},
	}
	for range 2 {
		got, err := m.ExplainMessageRating(t.Context(), 10, 1)
		if err != nil || got.Score != 15 || !slices.Equal(got.Reactions, want) {
			t.Fatalf("explanation: %+v %v", got, err)
		}
	}

	assertOfflineRating(t, m)
	calls := [4]int{bot.previews, stub.customCalls, len(stub.contextInputs), stub.emojiCalls}
	if calls != [4]int{1, 1, 1, 0} {
		t.Fatalf("calls (preview, custom, context, emoji): %v", calls)
	}
}

func assertOfflineRating(t *testing.T, m *Monitor) {
	t.Helper()
	m.bot = nil
	m.options.ThresholdHistoryWindow = 24 * time.Hour
	m.options.ThresholdMaturityAge = time.Hour
	m.options.Thresholds.TextMax = 100
	now := time.Now().Add(2 * time.Hour)
	thresholds, err := m.dynamicThresholds(10, now)
	if err != nil || thresholds[textCategory] != 15 {
		t.Fatalf("threshold: %v %v", thresholds, err)
	}
	if err := m.backfillLocal(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	var score int
	err = m.db.QueryRow(`SELECT lastScore FROM message_ratings WHERE chatId=10 AND messageId=1`).Scan(&score)
	if err != nil || score != 15 {
		t.Fatalf("backfill: %d %v", score, err)
	}
}

func TestCustomEmojiManualAndAltFallback(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, nil)
	stub := &stubClassifier{fail: true}
	m.classifier = stub
	if err := db.SaveCustomEmojiScore(m.db, 1, "🔥", -8, "sarcastic fire", "manual"); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveCustomEmojiScore(m.db, 1, "🔥", 9, "bright flame", "model"); err != nil {
		t.Fatal(err)
	}
	got, err := m.rateMessage(t.Context(), []db.Reaction{
		{DocumentID: 1, Emoticon: "🔥", UserID: 1},
		{DocumentID: 2, Emoticon: "🔥", UserID: 2},
		{DocumentID: 2, Emoticon: "🔥", UserID: 3},
	}, db.Message{ChatID: 10, ID: 2})
	if err != nil || got.ReactionsPos != 18 || got.ReactionsNeg != -8 || stub.customCalls != 1 {
		t.Fatalf("rating: %+v %v calls=%d", got, err, stub.customCalls)
	}
}
