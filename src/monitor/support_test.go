package monitor

import (
	"slices"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

func TestRecordedSupport(t *testing.T) {
	t.Chdir(t.TempDir())
	database, err := db.SetupDB()
	requireNoError(t, err)
	defer func() { _ = database.Close() }()
	msg, err := db.SaveMessage(&tg.Message{ID: 1, FromID: &tg.PeerUser{UserID: 42}}, 10, database)
	requireNoError(t, err)

	threshold := 10
	previous := []db.Reaction{{UserID: 2, Emoticon: "🔥", SentDate: time.Unix(100, 0)}}
	current := append(slices.Clone(previous), db.Reaction{UserID: 3, Emoticon: "🔥", SentDate: time.Unix(120, 0)})
	rate := func(before, after []db.Reaction, at int64) db.Rating {
		var live liveRating
		live.RatingBreakdown = rateMessageBreakdown(after, nil, msg, time.Time{}, scoreContext{observe: live.observe})
		return db.Rating{ChatID: msg.ChatID, MessageID: msg.ID, Category: "text", Threshold: &threshold, EvaluatedAt: at,
			RatingBreakdown: live.RatingBreakdown, Support: live.support(msg, threshold, before, after)}
	}

	initial := rate(nil, previous, 110)
	requireNoError(t, db.SaveRating(database, initial))
	check := func(scouts string, closer int64) {
		t.Helper()
		var got string
		var id int64
		const query = "SELECT scoutIds,coalesce(closerId,0) FROM post_support WHERE chatId=10 AND singleId=1"
		requireNoError(t, database.QueryRow(query).Scan(&got, &id))
		if got != scouts || id != closer {
			t.Fatalf("got %s, closer %d; want %s, closer %d", got, id, scouts, closer)
		}
	}
	check("[2]", 0)

	next := rate(previous, current, 130)
	if next.Score <= threshold || initial.Score > threshold {
		t.Fatalf("not a crossing: %d -> %d", initial.Score, next.Score)
	}
	dest := []string{"channel:99"}
	deliveries, err := db.QueueDeliveries(database, msg, dest, next)
	requireNoError(t, err)
	check("[2,3]", 3)

	// Re-evaluation and retries cannot change the event.
	requireNoError(t, db.SaveRating(database, initial))
	_, err = db.QueueDeliveries(database, msg, dest, initial)
	requireNoError(t, err)
	requireNoError(t, db.CompleteDelivery(database, deliveries[0], 99, []int{22}))
	check("[2,3]", 3)
}

func TestAmbiguousSupport(t *testing.T) {
	a, b := time.Unix(10, 0), time.Unix(20, 0)
	prev := []db.Reaction{{UserID: 2, SentDate: a}}
	now := []db.Reaction{prev[0], {UserID: 3, SentDate: b}}
	msg := db.Message{UserID: 1}
	for _, tc := range []struct {
		name    string
		last    vote
		before  []db.Reaction
		replies []db.Message
	}{
		{"self", vote{1, b, 8}, prev, nil},
		{"negative", vote{3, b, -8}, prev, nil},
		{"tie", vote{3, a, 8}, prev, nil},
		{"multiple new votes", vote{3, b, 8}, nil, nil},
		{"unchanged reactions", vote{3, b, 8}, now, nil},
		{"combined reply", vote{3, b, 8}, prev, []db.Message{{UserID: 3, SentDate: a}}},
		{"later reply", vote{3, b, 8}, prev, []db.Message{{UserID: 4, SentDate: b}}},
	} {
		r := liveRating{Score: 16, votes: []vote{{2, a, 8}, tc.last}, replies: tc.replies}
		if s := r.support(msg, 10, tc.before, now); s.CloserID != 0 {
			t.Errorf("%s: unexpected closer %d", tc.name, s.CloserID)
		}
	}
	votes := []vote{{1, a, 8}, {2, a, -8}, {3, a, 8}, {4, b, 8}, {5, b, 8}, {6, b, 8}}
	if got := earlyVoters(votes, 1); !slices.Equal(got, []int64{3}) {
		t.Fatalf("ambiguous scouts: %v", got)
	}
}
