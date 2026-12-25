package monitor

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/classifier"
	"github.com/sleroq/reactor/src/db"
)

func TestReplyProgress(t *testing.T) {
	if p := replyProgress(100, 50, 0, 0); p.RatePerMin != 0 || p.ETASeconds != 0 {
		t.Fatal(p)
	}
	if p := replyProgress(110, 40, 10, 30*time.Second); p.RatePerMin != 20 || p.ETASeconds != 120 {
		t.Fatal(p)
	}
}

func TestClassifierForwardCutoff(t *testing.T) {
	t.Chdir(t.TempDir())
	client := &historyClient{}
	m := newWatcher(t, client)
	m.classifier = &stubClassifier{}
	now := time.Now()
	since, err := db.EnsureClassifierLiveSince(m.db, now)
	requireNoError(t, err)
	m.classifierLiveSince, err = db.EnsureClassifierLiveSince(m.db, now.Add(time.Hour))
	requireNoError(t, err)
	if since != now.Unix() || m.classifierLiveSince != since {
		t.Fatal("classifier cutoff moved")
	}
	for _, id := range []int{1, 2} {
		raw := testMessage(id, 0)
		raw.Date = int(since) + id - 2
		msg, err := db.SaveMessage(raw, 10, m.db)
		requireNoError(t, err)
		updates, err := client.GetMessagesReactions(t.Context(), db.Chat{ID: 10}, []db.Message{msg})
		requireNoError(t, err)
		requireNoError(t, m.evaluate(t.Context(), db.Chat{ID: 10}, msg, updates[0].Reactions))
	}
	var count int
	row := m.db.QueryRow(`SELECT count(*) FROM message_ratings WHERE chatId=10 AND lastScore>lastThreshold`)
	requireNoError(t, row.Scan(&count))
	if count != 2 || len(client.sent) != 1 || client.sent[0] != 2 {
		t.Fatalf("rated %d sent %v", count, client.sent)
	}
}

type stubClassifier struct {
	model         string
	replyScores   map[string]int
	emojiScores   map[string]int
	fail          bool
	refuseID      int
	replyCalls    int
	emojiCalls    int
	customCalls   int
	contextInputs []classifier.ReactionContextInput
}

func (s *stubClassifier) Model() string { return s.model }

func (s *stubClassifier) ScoreReplies(_ context.Context, inputs []classifier.ReplyInput) (map[int]int, error) {
	s.replyCalls++
	if s.fail {
		return nil, errors.New("api unavailable")
	}
	out := make(map[int]int, len(inputs))
	for _, in := range inputs {
		if in.ID == s.refuseID {
			return nil, errors.Errorf("%w: no JSON", classifier.ErrInvalidResponse)
		}
		out[in.ID] = s.replyScores[in.ReplyBody]
	}
	return out, nil
}

func (s *stubClassifier) ScoreEmoji(_ context.Context, emoticon string) (int, error) {
	s.emojiCalls++
	if s.fail {
		return 0, errors.New("api unavailable")
	}
	return s.emojiScores[emoticon], nil
}

func (s *stubClassifier) ScoreCustomEmoji(ctx context.Context, alt string, image []byte, mime string) (int, string, error) {
	s.customCalls++
	if len(image) == 0 {
		score, err := s.ScoreEmoji(ctx, alt)
		return score, "", err
	}
	if string(image) != "preview" || mime != "image/webp" || alt != "👤" {
		return 0, "", errors.New("bad preview")
	}
	return -7, "mocking clown grin", nil
}

func (s *stubClassifier) ScoreContextualReaction(_ context.Context, in classifier.ReactionContextInput) (int, string, error) {
	s.contextInputs = append(s.contextInputs, in)
	if s.fail {
		return 0, "", errors.New("api unavailable")
	}
	if in.ParentBody == "job loss" {
		return -4, "sympathy after job loss", nil
	}
	return 6, "laughing at absurd joke", nil
}

func TestRateMessageClassifiesCachesAndFallsBackOnOutage(t *testing.T) {
	t.Chdir(t.TempDir())
	stub := &stubClassifier{
		model:       "hy4-flash",
		replyScores: map[string]int{"кринж": -9, "инсейн": 9, "обычное обсуждение": 0},
		emojiScores: map[string]int{"❌": -7, "💚": 8},
	}
	m := newWatcher(t, &historyClient{})
	m.classifier = stub

	save := func(id int, user int64, parent int, body string) db.Message {
		t.Helper()
		msg := &tg.Message{ID: id, Date: int(time.Now().Unix()), FromID: &tg.PeerUser{UserID: user}, Message: body}
		if parent != 0 {
			msg.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: parent}
		}
		saved, err := db.SaveMessage(msg, 10, m.db)
		requireNoError(t, err)
		return saved
	}

	parent := save(1, 100, 0, "post")
	save(2, 1, 1, "кринж")
	save(3, 2, 1, "инсейн")
	save(4, 3, 1, "обычное обсуждение")
	save(5, 100, 1, "инсейн")
	checkCachedRating(t, m, stub, parent)

	// Teach phrase fallback "кринж" (need 5 samples; 1 already saved above).
	var seed []db.ReplyScore
	for id := 10; id < 14; id++ {
		entry := db.ReplyScore{ChatID: 10, MessageID: id, ParentID: 99, Score: -9, Model: "hy4-flash", Phrase: "кринж"}
		seed = append(seed, entry)
	}
	requireNoError(t, db.SaveReplyScores(m.db, seed))

	// Simulate API outage on a new message: learned phrase + cached emoji + regex fallback must still work.
	stub.fail = true
	parent2 := save(20, 100, 0, "post2")
	save(21, 10, 20, "КРИНЖ!!!")
	save(22, 11, 20, "Ахахах")

	outageReactions := []db.Reaction{{ChatID: 10, MessageID: 20, UserID: 12, Emoticon: "❌"}}
	outageGot, err := m.rateMessage(t.Context(), outageReactions, parent2)
	requireNoError(t, err)
	// Cached emoji ❌ (-7) + learned phrase "кринж" (-9) + fixed heuristic "Ахахах" (+8) = -8.
	if outageGot.ReactionsNeg != -7 || outageGot.RepliesBonus != -1 || outageGot.PositiveReplies != 1 || outageGot.Score != -8 {
		t.Fatalf("outage fallback = %+v", outageGot)
	}
}

func checkCachedRating(t *testing.T, m *Monitor, stub *stubClassifier, parent db.Message) {
	t.Helper()
	reactions := []db.Reaction{
		{ChatID: 10, MessageID: 1, UserID: 1, Emoticon: "❌"},
		{ChatID: 10, MessageID: 1, UserID: 4, Emoticon: "💚"},
		{ChatID: 10, MessageID: 1, UserID: 5, Emoticon: "👤", DocumentID: 57},
	}

	// Reactions: User 1 (-7), User 4 (+8), User 5 (unreadable custom alt -> +1).
	// Replies: User 1 (-9 -> capped at -10, delta -3), User 2 (+9), User 3 (0), User 100 (self-reply skipped).
	want := RatingBreakdown{
		ReactionsPos:    9,
		ReactionsNeg:    -7,
		CritiqueNeg:     -7,
		PositiveReplies: 1,
		NegativeReplies: 1,
		RepliesPos:      9,
		RepliesNeg:      -3,
		RepliesBonus:    6,
		Score:           8,
	}
	// The second pass must use SQLite without additional API calls.
	for _, pass := range []string{"first", "cached"} {
		got, err := m.rateMessage(t.Context(), reactions, parent)
		requireNoError(t, err)
		if got.RatingBreakdown != want {
			t.Fatalf("%s rateMessage = %+v, want %+v", pass, got, want)
		}
		if stub.replyCalls != 1 || stub.emojiCalls != 2 {
			t.Fatalf("%s calls = (replies=%d emojis=%d), want (1, 2)", pass, stub.replyCalls, stub.emojiCalls)
		}
	}
}

func seedBackfillReplies(t *testing.T, m *Monitor) {
	t.Helper()
	if _, err := db.SaveMessage(&tg.Message{ID: 1, Date: 100, FromID: &tg.PeerUser{UserID: 1}, Message: "pic"}, 10, m.db); err != nil {
		t.Fatal(err)
	}
	for id := 2; id <= 6; id++ {
		reply := &tg.Message{
			ID: id, Date: 100 + id, FromID: &tg.PeerUser{UserID: int64(id)},
			ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 1}, Message: "недооц",
		}
		if _, err := db.SaveMessage(reply, 10, m.db); err != nil {
			t.Fatal(err)
		}
	}

}

func TestBackfillReplyPassIsolatesRefusal(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, &historyClient{})
	seedBackfillReplies(t, m)
	stub := &stubClassifier{model: "hy4-flash", replyScores: map[string]int{"недооц": 8}, refuseID: 4}
	m.classifier = stub
	cursors := []int{0}
	n := m.backfillReplyPass(t.Context(), []int64{10}, cursors, &atomic.Bool{})
	if n != 5 || cursors[0] != 2 {
		t.Fatalf("processed %d, cursor %d; want 5, 2", n, cursors[0])
	}
	models := make(map[int]string)
	scores, err := db.LoadParentReplyScores(m.db, 10, 1, models)
	if err != nil {
		t.Fatal(err)
	}
	for id := 2; id <= 6; id++ {
		score, model := 8, stub.model
		if id == 4 {
			score, model = 0, "refused"
		}
		if scores[id] != score || models[id] != model {
			t.Errorf("reply %d: got %d/%s, want %d/%s", id, scores[id], models[id], score, model)
		}
	}
	checkBackfillPhraseCounts(t, m)
}

func checkBackfillPhraseCounts(t *testing.T, m *Monitor) {
	t.Helper()
	var positive, neutral int
	row := m.db.QueryRow("SELECT posCount, noneCount FROM phrase_fallbacks WHERE phrase = 'недооц'")
	if err := row.Scan(&positive, &neutral); err != nil {
		t.Fatal(err)
	}
	if positive != 4 || neutral != 0 {
		t.Fatalf("phrase counts = %d positive, %d neutral; want 4, 0", positive, neutral)
	}
}

func TestBackfillReplyPassRetriesOutage(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, &historyClient{})
	seedBackfillReplies(t, m)
	stub := &stubClassifier{fail: true}
	m.classifier = stub
	cursors := []int{7}
	n := m.backfillReplyPass(t.Context(), []int64{10}, cursors, &atomic.Bool{})
	if n != 0 || cursors[0] != 7 || stub.replyCalls != 1 {
		t.Fatalf("processed %d, cursor %d, calls %d; want 0, 7, 1", n, cursors[0], stub.replyCalls)
	}
	scores, err := db.GetReplyScoresForParent(m.db, 10, 1)
	if err != nil || len(scores) != 0 {
		t.Fatalf("scores after outage = %v, %v; want none", scores, err)
	}
}

func TestBackfillReplyBatchPersistsScoresAndFallbacks(t *testing.T) {
	t.Chdir(t.TempDir())
	stub := &stubClassifier{
		model:       "hy4-flash",
		replyScores: map[string]int{"недооц": 8},
	}
	m := newWatcher(t, &historyClient{})
	m.classifier = stub

	seedBackfillReplies(t, m)
	n, next, err := m.backfillReplyBatch(t.Context(), 10, 10, 0)
	if err != nil || n != 5 {
		t.Fatalf("backfillReplyBatch = %d, %v; want 5", n, err)
	}
	n2, _, err := m.backfillReplyBatch(t.Context(), 10, 10, next)
	if err != nil || n2 != 0 {
		t.Fatalf("second backfillReplyBatch = %d, %v; want 0", n2, err)
	}
	fallbacks, err := db.LoadPhraseFallbacks(m.db)
	if err != nil || fallbacks["недооц"] != 8 {
		t.Fatalf("fallbacks = %+v, %v; want недооц=8", fallbacks, err)
	}
}
