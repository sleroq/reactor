package monitor

import (
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

func TestThresholdReachedAt(t *testing.T) {
	vote := func(user, at int64, emoji string) db.Reaction {
		return db.Reaction{UserID: user, SentDate: time.Unix(at, 0), Emoticon: emoji}
	}
	a, b, c := vote(2, 20, "👍"), vote(3, 30, "👍"), vote(4, 50, "👍")
	reply := db.Message{ID: 8, UserID: 2, Body: "good", SentDate: time.Unix(25, 0)}
	scores := scoreContext{replyScores: map[int]db.ReplyScoreEntry{8: {Score: 12}}}
	for _, tc := range []struct {
		name      string
		votes     []db.Reaction
		replies   []db.Message
		threshold int
		want      int64
	}{
		{"strict and first", []db.Reaction{c, vote(5, 40, "👎"), b, a}, nil, 8, 30},
		{"one per voter", []db.Reaction{a, vote(2, 25, "👍"), b}, nil, 8, 30},
		{"same second cancels", []db.Reaction{a, b, vote(5, 30, "👎"), c}, nil, 8, 50},
		{"reply crosses first", []db.Reaction{a, b}, []db.Message{reply}, 8, 0},
		{"reply capped", []db.Reaction{a, b}, []db.Message{reply}, 14, 30},
		{"mixed second reply sufficient", []db.Reaction{a, vote(3, 25, "👍")}, []db.Message{reply}, 8, 0},
		{"author penalty", []db.Reaction{a, b, c}, []db.Message{{UserID: 1, Body: "мяу", SentDate: reply.SentDate}}, 8, 50},
		{"before post", []db.Reaction{vote(5, 9, "👍"), a, b}, nil, 8, 0},
		{"missing reaction time", []db.Reaction{a, b, {UserID: 5}}, nil, 8, 0},
		{"missing reply time", []db.Reaction{a, b}, []db.Message{{UserID: 5}}, 8, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := db.Message{UserID: 1, SentDate: time.Unix(10, 0)}
			if got := thresholdReachedAt(msg, tc.votes, tc.replies, scores, tc.threshold); got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}

func TestEvaluateDelayedThreshold(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, &historyClient{})
	m.thresholdsCache[10] = cachedThresholds{
		values:    map[messageCategory]int{textCategory: 8},
		expiresAt: time.Now().Add(time.Hour),
	}
	msg, err := db.SaveMessage(testMessage(1, time.Hour), 10, m.db)
	requireNoError(t, err)
	update := tg.MessageReactions{Results: []tg.ReactionCount{{Count: 3}}}
	for _, offset := range []int64{90, 60, 30} {
		peer := tg.MessagePeerReaction{
			PeerID:   &tg.PeerUser{UserID: offset},
			Date:     int(msg.SentDate.Unix() + offset),
			Reaction: &tg.ReactionEmoji{Emoticon: "👍"},
		}
		update.RecentReactions = append(update.RecentReactions, peer)
	}
	requireNoError(t, m.evaluate(t.Context(), db.Chat{ID: 10}, msg, update))
	var got int64
	const query = `SELECT thresholdReachedAt FROM post_support WHERE chatId=10 AND singleId=1 AND closerId IS NULL AND decidedAt>thresholdReachedAt`
	requireNoError(t, m.db.QueryRow(query).Scan(&got))
	if want := msg.SentDate.Unix() + 60; got != want {
		t.Fatalf("got %d, want %d", got, want)
	}
}
