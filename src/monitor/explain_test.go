package monitor

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

type explanationClient struct{ historyClient }

func (*explanationClient) GetCustomEmoji(context.Context, []int64) (map[int64]string, error) {
	return map[int64]string{55: "❌"}, nil
}
func (*explanationClient) GetMessagesReactions(context.Context, db.Chat, []db.Message) ([]*tg.UpdateMessageReactions, error) {
	reactions := tg.MessageReactions{Results: []tg.ReactionCount{{Count: 6}}}
	return []*tg.UpdateMessageReactions{{MsgID: 3, Reactions: reactions}}, nil
}
func (*explanationClient) GetReactionsList(context.Context, db.Message, int64) (*tg.MessagesMessageReactionsList, error) {
	return &tg.MessagesMessageReactionsList{Reactions: []tg.MessagePeerReaction{
		{PeerID: &tg.PeerUser{UserID: 2}, Reaction: &tg.ReactionEmoji{Emoticon: "👍"}},
		{PeerID: &tg.PeerUser{UserID: 2}, Reaction: &tg.ReactionEmoji{Emoticon: "💚"}},
		{PeerID: &tg.PeerUser{UserID: 3}, Reaction: &tg.ReactionCustomEmoji{DocumentID: 55}},
		{PeerID: &tg.PeerUser{UserID: 7}, Reaction: &tg.ReactionEmoji{Emoticon: "💚"}},
		{PeerID: &tg.PeerUser{UserID: 8}, Reaction: &tg.ReactionEmoji{Emoticon: "👤"}},
		{PeerID: &tg.PeerUser{UserID: 9}, Reaction: &tg.ReactionEmoji{Emoticon: "👍"}},
	}}, nil
}

func seedExplanation(t *testing.T, m *Monitor) {
	t.Helper()
	parent := testMessage(3, 0)
	parent.Message = "мяу"
	if _, err := db.SaveMessage(parent, 10, m.db); err != nil {
		t.Fatal(err)
	}
	for i, r := range []struct {
		user int64
		body string
	}{
		{2, "  очень\n" + strings.Repeat("я", 30)}, {3, "кринж"}, {4, "сияние"}, {5, "кек"}, {6, "discussion"}, {1, "мяу"}, {2, "кек"},
	} {
		reply := testMessage(i+4, 0)
		reply.FromID = &tg.PeerUser{UserID: r.user}
		reply.Message = r.body
		reply.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: 3}
		if _, err := db.SaveMessage(reply, 10, m.db); err != nil {
			t.Fatal(err)
		}
	}

	if err := db.SaveEmojiScore(m.db, "❌", -7, "model"); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveEmojiScore(m.db, "💚", 5, "manual"); err != nil {
		t.Fatal(err)
	}

	rows := []db.ReplyScore{
		{ChatID: 10, ParentID: 3, MessageID: 4, Score: 12, Model: "alpha", PromptVersion: 2, Label: "praise_strong", Confidence: "high", Reason: "clear praise"},
		{ChatID: 10, ParentID: 3, MessageID: 5, Score: -12, Model: "beta", PromptVersion: 2, Label: "reject", Confidence: "high", Reason: "explicit rejection"},
	}
	for i := range 5 {
		sample := db.ReplyScore{
			ChatID: 10, ParentID: 99, MessageID: 100 + i,
			Score: 6, Model: "alpha", Phrase: "сияние",
		}
		rows = append(rows, sample)
	}
	if err := db.SaveReplyScores(m.db, rows); err != nil {
		t.Fatal(err)
	}
}

func TestReplySnippet(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"  раз\nдва\tтри  ", "раз два три"},
		{"раз два три четыре", "раз два три…"},
		{strings.Repeat("я", 20), strings.Repeat("я", 20)},
		{strings.Repeat("я", 21), strings.Repeat("я", 19) + "…"},
		{strings.Repeat("я", 18) + " да", strings.Repeat("я", 18) + "…"},
	} {
		if got := replySnippet(tc.body); got != tc.want {
			t.Errorf("replySnippet(%q) = %q, want %q", tc.body, got, tc.want)
		}
	}
}

func TestExplainMissingMessage(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, &explanationClient{})
	if _, err := m.ExplainMessageRating(t.Context(), 10, 3); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing: %v", err)
	}
}

func checkExplanationRating(t *testing.T, m *Monitor, got RatingExplanation) {
	t.Helper()
	score, threshold, err := m.MessageRating(t.Context(), 10, 3)
	if err != nil || score != 8 || got.Score != score || got.Threshold != threshold || got.ChatID != 10 || got.Category != "text" {
		t.Fatalf("explanation %+v vs %d/%d: %v", got, score, threshold, err)
	}
}

func TestExplainMessageRating(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, &explanationClient{})
	seedExplanation(t, m)
	got, err := m.ExplainMessageRating(t.Context(), 10, 3)
	if err != nil {
		t.Fatal(err)
	}
	checkExplanationRating(t, m, got)
	counts := [4]int{got.StopWordCount, got.StopWordPenalty, got.NeutralReplies, got.SelfReplies}
	if counts != [4]int{2, -20, 1, 1} {
		t.Fatalf("counts: %+v", got)
	}
	reactions := []ReactionExplanation{
		{Emoji: "👍", Count: 2, Points: 8, Total: 16, Source: "table"},
		{Emoji: "❌", Custom: true, Count: 1, Points: -7, Total: -7, Source: "model", DocumentID: 55},
		{Emoji: "💚", Count: 1, Points: 5, Total: 5, Source: "manual"},
		{Emoji: "👤", Count: 1, Points: 1, Total: 1, Source: "fallback"},
	}
	if !slices.Equal(got.Reactions, reactions) {
		t.Fatalf("reactions: %+v", got.Reactions)
	}
	replies := []ReplyExplanation{
		{2, 4, "очень " + strings.Repeat("я", 13) + "…", "model:alpha", "clear praise", 12, 6, 14},
		{3, 5, "кринж", "model:beta", "explicit rejection", -12, -7, -14},
		{4, 6, "сияние", "phrase", "", 6, 6, 0},
		{5, 7, "кек", "regex", "", 8, 8, 0},
	}
	if !slices.Equal(got.Replies, replies) {
		t.Fatalf("replies: %+v", got.Replies)
	}
}
