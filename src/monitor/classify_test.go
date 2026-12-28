package monitor

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
	mu            sync.Mutex
	model         string
	verdicts      map[string]classifier.ReplyVerdict
	rateLimit     *classifier.RateLimitError
	rateLimitID   int
	emojiScores   map[string]int
	fail          bool
	refuseID      int
	replyCalls    int
	emojiCalls    int
	customCalls   int
	contextInputs []classifier.ReactionContextInput
}

func (s *stubClassifier) Model() string { return s.model }

func (s *stubClassifier) ScoreReplies(_ context.Context, inputs []classifier.ReplyInput) (map[int]classifier.ReplyVerdict, error) {
	s.mu.Lock()
	s.replyCalls++
	rateLimit := s.rateLimit
	rateLimitID := s.rateLimitID
	fail := s.fail
	refuseID := s.refuseID
	s.mu.Unlock()
	if rateLimit != nil && rateLimitID == 0 {
		return nil, rateLimit
	}
	if fail {
		return nil, errors.New("api unavailable")
	}
	out := make(map[int]classifier.ReplyVerdict, len(inputs))
	for _, in := range inputs {
		if rateLimit != nil && in.ID == rateLimitID {
			return nil, rateLimit
		}
		if in.ID == refuseID {
			return nil, errors.Errorf("%w: no JSON", classifier.ErrInvalidResponse)
		}
		out[in.ID] = s.verdicts[in.ReplyBody]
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
		model: "hy4-flash",
		verdicts: map[string]classifier.ReplyVerdict{
			"кринж":              {Score: -12, Label: "reject", Confidence: "high", Reason: "explicit rejection"},
			"инсейн":             {Score: 12, Label: "praise_strong", Confidence: "high"},
			"обычное обсуждение": {Label: "neutral", Confidence: "high"},
		},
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
	requireNoError(t, db.SaveReplyScores(m.db, []db.ReplyScore{{ChatID: 10, MessageID: 2, ParentID: 1, Score: -4}}))
	checkCachedRating(t, m, stub, parent)
	entries, err := db.LoadParentReplyEntries(m.db, 10, 1)
	requireNoError(t, err)
	want := db.ReplyScoreEntry{Label: "reject", Confidence: "high", Score: -12, Reason: "explicit rejection",
		Model: stub.model, PromptVersion: classifier.CurrentReplyPromptVersion}
	if entries[2] != want {
		t.Fatalf("upgraded verdict = %+v, want %+v", entries[2], want)
	}

	// Teach phrase fallback "кринж" (need 5 samples; 1 already saved above).
	var seed []db.ReplyScore
	for id := 10; id < 14; id++ {
		entry := db.ReplyScore{ChatID: 10, MessageID: id, ParentID: 99, Score: -12,
			Model: "hy4-flash", PromptVersion: 2, Phrase: "кринж"}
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
	// Cached emoji ❌ (-7) + learned phrase "кринж" (-12) + fixed heuristic "Ахахах" (+8) = -11.
	if outageGot.ReactionsNeg != -7 || outageGot.RepliesBonus != -4 || outageGot.PositiveReplies != 1 || outageGot.Score != -11 {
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
	// Replies: User 1 (-12 -> capped at -14, delta -7), User 2 (+12), User 3 (0), User 100 (self-reply skipped).
	want := RatingBreakdown{
		ReactionsPos:    9,
		ReactionsNeg:    -7,
		CritiqueNeg:     -7,
		PositiveReplies: 1,
		NegativeReplies: 1,
		RepliesPos:      12,
		RepliesNeg:      -7,
		RepliesBonus:    5,
		Score:           7,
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
	stub := &stubClassifier{model: "hy4-flash", verdicts: map[string]classifier.ReplyVerdict{
		"недооц": {Score: 12, Label: "praise_strong", Confidence: "high"},
	}, refuseID: 4}
	m.classifier = stub
	cursors := []int{0}
	n, _ := m.backfillReplyPass(t.Context(), []int64{10}, cursors, 1, &atomic.Bool{})
	if n != 5 || cursors[0] != 2 {
		t.Fatalf("processed %d, cursor %d; want 5, 2", n, cursors[0])
	}
	scores, err := db.LoadParentReplyEntries(m.db, 10, 1)
	if err != nil {
		t.Fatal(err)
	}
	for id := 2; id <= 6; id++ {
		score, model := 12, stub.model
		if id == 4 {
			score, model = 0, "refused"
		}
		entry := scores[id]
		if entry.Score != score || entry.Model != model || entry.PromptVersion != classifier.CurrentReplyPromptVersion {
			t.Errorf("reply %d: got %+v, want %d/%s at current prompt", id, entry, score, model)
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

func TestIgnoredVotesExcludedFromLiveRatingAndStats(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, nil)
	stub := &stubClassifier{}
	m.classifier = stub
	parent, err := db.SaveMessage(testMessage(1, 0), 10, m.db)
	requireNoError(t, err)
	const ignored = 6791448319
	reply := testMessage(2, 0)
	reply.FromID = &tg.PeerUser{UserID: ignored}
	reply.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: 1}
	reply.Message = "+"
	_, err = db.SaveMessage(reply, 10, m.db)
	requireNoError(t, err)
	reaction := db.Reaction{ChatID: 10, MessageID: 1, UserID: ignored, Emoticon: "❤", SentDate: time.Now()}
	requireNoError(t, db.SaveReaction(m.db, reaction))

	trace := &ratingTrace{selected: make(map[int64]ReplyExplanation)}
	got, err := m.rateWithTrace(t.Context(), []db.Reaction{reaction}, parent, trace)
	requireNoError(t, err)
	if got.RatingBreakdown != (RatingBreakdown{}) || trace.NeutralReplies != 0 || len(trace.Replies)+len(trace.Reactions) != 0 {
		t.Fatalf("ignored votes in rating: %+v, trace: %+v", got.RatingBreakdown, trace)
	}
	n, _, err := m.backfillReplyBatch(t.Context(), 10, 10, 0)
	requireNoError(t, err)
	if n != 0 || stub.replyCalls != 0 {
		t.Fatalf("backfilled %d, classifier calls %d", n, stub.replyCalls)
	}

	// A result already in flight must not leak into voter days.
	entry := db.ReplyScore{ChatID: 10, MessageID: 2, ParentID: 1, Score: 12, PromptVersion: 2}
	requireNoError(t, db.SaveReplyScores(m.db, []db.ReplyScore{entry}))
	tx, err := m.db.Begin()
	requireNoError(t, err)
	defer func() { _ = tx.Rollback() }()
	days, err := VoterDays(t.Context(), tx, 10)
	requireNoError(t, err)
	if len(days) != 0 {
		t.Fatalf("ignored voter days: %+v", days)
	}
}

func TestReplyBackfillRateLimit(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, nil)
	seedBackfillReplies(t, m)
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct{ retryAfter, delay time.Duration }{
			{35 * time.Second, 35 * time.Second},
			{0, 15 * time.Second},
		} {
			stub := &stubClassifier{rateLimit: &classifier.RateLimitError{StatusCode: 429, RetryAfter: tc.retryAfter}}
			m.classifier = stub
			// Stop just after the first retry, during the second wait.
			ctx, cancel := context.WithTimeout(t.Context(), tc.delay+time.Second)
			err := m.classifyBackfillLoop(ctx, []int64{10}, &atomic.Bool{}, nil)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || stub.replyCalls != 2 {
				t.Fatalf("Retry-After %s: %d calls, %v", tc.retryAfter, stub.replyCalls, err)
			}
		}
	})
}

func TestBackfillReplyPassRetriesOutage(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, &historyClient{})
	seedBackfillReplies(t, m)
	stub := &stubClassifier{fail: true}
	m.classifier = stub
	cursors := []int{7}
	n, _ := m.backfillReplyPass(t.Context(), []int64{10}, cursors, 1, &atomic.Bool{})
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
		model:    "hy4-flash",
		verdicts: map[string]classifier.ReplyVerdict{"недооц": {Score: 12, Label: "praise_strong", Confidence: "high"}},
	}
	m := newWatcher(t, &historyClient{})
	m.classifier = stub

	seedBackfillReplies(t, m)
	rating := db.Rating{ChatID: 10, MessageID: 1, Category: "text", Score: 100}
	requireNoError(t, db.SaveRating(m.db, rating))
	requireNoError(t, db.SaveReplyScores(m.db, []db.ReplyScore{{ChatID: 10, MessageID: 2, ParentID: 1, Score: -4}}))
	n, next, err := m.backfillReplyBatch(t.Context(), 10, 10, 0)
	if err != nil || n != 5 {
		t.Fatalf("backfillReplyBatch = %d, %v; want 5", n, err)
	}
	n2, _, err := m.backfillReplyBatch(t.Context(), 10, 10, next)
	if err != nil || n2 != 0 {
		t.Fatalf("second backfillReplyBatch = %d, %v; want 0", n2, err)
	}
	fallbacks, err := db.LoadPhraseFallbacks(m.db)
	if err != nil || fallbacks["недооц"] != 12 {
		t.Fatalf("fallbacks = %+v, %v; want недооц=12", fallbacks, err)
	}
	var count int
	requireNoError(t, m.db.QueryRow(`SELECT count(*) FROM message_ratings WHERE chatId=10 AND messageId=1
		AND peakScore=60 AND lastScore=60 AND repliesPos=60 AND positiveReplies=5`).Scan(&count))
	if count != 1 {
		t.Fatal("backfill did not recompute the rated parent")
	}
}

func TestBackfillReplyWavePartialRateLimit(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, &historyClient{})
	_, err := db.SaveMessage(&tg.Message{ID: 1, Date: 100, FromID: &tg.PeerUser{UserID: 1}, Message: "pic"}, 10, m.db)
	requireNoError(t, err)
	for id := 2; id <= 7; id++ {
		reply := &tg.Message{
			ID: id, Date: 100 + id, FromID: &tg.PeerUser{UserID: int64(id)},
			ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 1}, Message: "ор",
		}
		_, err := db.SaveMessage(reply, 10, m.db)
		requireNoError(t, err)
	}
	stub := &stubClassifier{
		model:       "hy4-flash",
		verdicts:    map[string]classifier.ReplyVerdict{"ор": {Score: 12, Label: "praise_strong", Confidence: "high"}},
		rateLimit:   &classifier.RateLimitError{StatusCode: 429, RetryAfter: 20 * time.Second},
		rateLimitID: 5, // chunks (newest-first, size 2): [7,6] ok, [5,4] 429, [3,2] ok
	}
	m.classifier = stub

	n, next, err := m.backfillReplyWave(t.Context(), 10, 2, 3, 0)
	var rl *classifier.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 20*time.Second {
		t.Fatalf("expected rate limit error, got %v", err)
	}
	if n != 4 || next != 6 || stub.replyCalls != 3 {
		t.Fatalf("wave saved %d, cursor %d, calls %d; want 4, 6, 3", n, next, stub.replyCalls)
	}

	// Next wave with cleared rate limit finishes the remaining [5,4] chunk cleanly.
	stub.rateLimit = nil
	n2, next2, err := m.backfillReplyWave(t.Context(), 10, 2, 2, next)
	requireNoError(t, err)
	if n2 != 2 || next2 != 4 {
		t.Fatalf("second wave saved %d, cursor %d; want 2, 4", n2, next2)
	}
}

func TestAdjustBackfillWorkers(t *testing.T) {
	w, clean := adjustBackfillWorkers(4, 5, 0, 15*time.Second)
	if w != 2 || clean != 0 {
		t.Fatalf("backoff workers=%d clean=%d; want 2, 0", w, clean)
	}
	for range replyBackfillRampWaves {
		w, clean = adjustBackfillWorkers(w, clean, 10, 0)
	}
	if w != 3 || clean != 0 {
		t.Fatalf("ramped workers=%d clean=%d; want 3, 0", w, clean)
	}
}
