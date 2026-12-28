package classifier

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sleroq/reactor/src/helpers"
)

type replyFixture struct {
	ID          int    `json:"id"`
	Category    string `json:"category"`
	ParentBody  string `json:"parent_body"`
	ParentPhoto bool   `json:"parent_photo"`
	ParentFwd   bool   `json:"parent_fwd"`
	ReplyBody   string `json:"reply_body"`
	Expected    string `json:"expected"` // "positive", "negative", "none"
}

type reactionFixture struct {
	Emoji            string `json:"emoji"`
	Known            bool   `json:"known"`
	ExpectedScore    int    `json:"expected_score"`
	ExpectedPolarity string `json:"expected_polarity"` // "positive", "neutral", "negative"
}

type contextFixture struct {
	Emoji       string `json:"emoji"`
	ParentBody  string `json:"parent_body"`
	ParentPhoto bool   `json:"parent_photo"`
	ParentFwd   bool   `json:"parent_fwd"`
	Min         int    `json:"min"`
	Max         int    `json:"max"`
}

func loadFixtures[T any](t *testing.T, name string) []T {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var cases []T
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

func TestEvalFixturesAndHeuristicBaseline(t *testing.T) {
	replies := loadFixtures[replyFixture](t, "eval_replies.json")
	reactions := loadFixtures[reactionFixture](t, "eval_reactions.json")
	contexts := loadFixtures[contextFixture](t, "eval_context_reactions.json")
	if len(replies) < 88 || len(reactions) < 20 {
		t.Fatalf("unexpected fixture sizes: replies=%d reactions=%d", len(replies), len(reactions))
	}

	checkContextFixtures(t, contexts)
	checkHeuristicBaseline(t, replies)
	for _, tc := range reactions {
		if !tc.Known {
			continue
		}
		score, err := helpers.ReactionPositivity(tc.Emoji)
		if err != nil || score != tc.ExpectedScore {
			t.Errorf("known reaction %q = %d, %v; want %d", tc.Emoji, score, err, tc.ExpectedScore)
		}
	}
}

func checkContextFixtures(t *testing.T, contexts []contextFixture) {
	t.Helper()
	if len(contexts) < 12 {
		t.Fatalf("only %d contextual reaction fixtures", len(contexts))
	}
	for _, tc := range contexts {
		if strings.TrimSpace(tc.ParentBody) == "" || !helpers.IsContextDependentEmoji(tc.Emoji) || tc.Min < -10 || tc.Max > 10 || tc.Min >= tc.Max {
			t.Errorf("invalid contextual reaction fixture: %+v", tc)
		}
	}

}
func checkHeuristicBaseline(t *testing.T, replies []replyFixture) {
	t.Helper()
	var posTP, posFP int
	for _, tc := range replies {
		if tc.Expected != "positive" && tc.Expected != "negative" && tc.Expected != "none" {
			t.Fatalf("invalid expected label on id %d: %q", tc.ID, tc.Expected)
		}
		gotPos := helpers.IsPositiveReply(tc.ReplyBody)
		if gotPos && tc.Expected == "positive" {
			posTP++
		} else if gotPos {
			posFP++
		}
	}
	if posFP > 0 {
		t.Errorf("heuristic baseline had false positives on fixtures: posFP=%d", posFP)
	}
	if posTP < 12 {
		t.Errorf("heuristic baseline positive recall too low on fixtures: posTP=%d", posTP)
	}

}

// TestEvalModels runs the checked-in reply and reaction fixtures against one or
// more live models to evaluate prompt or model changes.
//
// Example:
//
//	REACTOR_EVAL=1 REACTOR_OPENCODE_API_KEY=... \
//	  REACTOR_EVAL_MODELS="hy4-flash,iceman-contributor-free,systemone:jev-1.16" \
//	  go test ./src/classifier -run TestEvalModels -v
func TestEvalModels(t *testing.T) {
	if os.Getenv("REACTOR_EVAL") != "1" {
		t.Skip("set REACTOR_EVAL=1 to run live model evaluation")
	}
	apiKey := os.Getenv("REACTOR_OPENCODE_API_KEY")
	if apiKey == "" {
		apiKey = os.Getenv("OPENCODE_TOKEN")
	}
	if apiKey == "" {
		t.Fatal("REACTOR_OPENCODE_API_KEY or OPENCODE_TOKEN is required when REACTOR_EVAL=1")
	}

	modelSpec := os.Getenv("REACTOR_EVAL_MODELS")
	if modelSpec == "" {
		modelSpec = DefaultModel
	}
	replies := loadFixtures[replyFixture](t, "eval_replies.json")
	reactions := loadFixtures[reactionFixture](t, "eval_reactions.json")
	contexts := loadFixtures[contextFixture](t, "eval_context_reactions.json")

	for raw := range strings.SplitSeq(modelSpec, ",") {
		spec := strings.TrimSpace(raw)
		if spec == "" {
			continue
		}
		api := APIChat
		model := spec
		if after, ok := strings.CutPrefix(spec, "systemone:"); ok {
			api = APISystemOne
			model = after
		} else if after, ok := strings.CutPrefix(spec, "chat:"); ok {
			model = after
		}
		t.Run(spec, func(t *testing.T) {
			client, err := New(Config{
				APIKey:    apiKey,
				API:       api,
				Model:     model,
				BaseURL:   os.Getenv("REACTOR_EVAL_BASE_URL"),
				BatchSize: DefaultBatchSize,
			})
			if err != nil {
				t.Fatal(err)
			}
			evalReplies(t, client, replies)
			evalReactions(t, client, reactions)
			evalContextReactions(t, client, contexts)
		})
	}
}

func evalContextReactions(t *testing.T, client *Client, cases []contextFixture) {
	t.Helper()
	correct := 0
	for _, tc := range cases {
		in := ReactionContextInput{
			ParentBody: tc.ParentBody, ParentPhoto: tc.ParentPhoto, ParentFwd: tc.ParentFwd, Emoticon: tc.Emoji,
		}
		score, reason, err := client.ScoreContextualReaction(t.Context(), in)
		if err != nil {
			t.Errorf("ScoreContextualReaction(%s, %q): %v", tc.Emoji, tc.ParentBody, err)
			continue
		}
		if score >= tc.Min && score <= tc.Max {
			correct++
		} else {
			t.Logf("CONTEXT MISS %s parent=%q expected=%d..%d got=%d reason=%q",
				tc.Emoji, tc.ParentBody, tc.Min, tc.Max, score, reason)
		}
	}
	t.Logf("CONTEXT model=%s in range=%d/%d", client.Model(), correct, len(cases))
}

func evalReplies(t *testing.T, client *Client, replies []replyFixture) {
	t.Helper()
	inputs := make([]ReplyInput, len(replies))
	for i, tc := range replies {
		inputs[i] = ReplyInput{
			ID:          tc.ID,
			ParentBody:  tc.ParentBody,
			ParentPhoto: tc.ParentPhoto,
			ParentFwd:   tc.ParentFwd,
			ReplyBody:   tc.ReplyBody,
		}
	}

	start := time.Now()
	verdicts, err := client.ScoreReplies(t.Context(), inputs)
	if err != nil {
		t.Fatalf("ScoreReplies failed: %v", err)
	}
	replyElapsed := time.Since(start)

	var stats evalReplyStats
	for _, tc := range replies {
		stats.record(t, tc, verdicts[tc.ID])
	}

	posP, posR, posF1 := stats.pos.prf()
	negP, negR, negF1 := stats.neg.prf()
	t.Logf("REPLIES model=%s acc=%.1f%% (%d/%d) pos=%.1f/%.1f/%.1f%% neg=%.1f/%.1f/%.1f%% debates=%d/%d flips=%d elapsed=%s",
		client.Model(),
		float64(stats.correct)*100/float64(len(replies)), stats.correct, len(replies),
		posP*100, posR*100, posF1*100,
		negP*100, negR*100, negF1*100,
		stats.debateRejected, stats.debateTotal, stats.flips, replyElapsed.Round(time.Millisecond),
	)
}

type evalReplyStats struct {
	correct, flips, debateTotal, debateRejected int
	pos, neg                                    evalClassStats
}

func (s *evalReplyStats) record(t *testing.T, tc replyFixture, verdict ReplyVerdict) {
	t.Helper()
	pred := "none"
	if verdict.Score > 0 {
		pred = "positive"
	} else if verdict.Score < 0 {
		pred = "negative"
	}

	if tc.Category == "debate" {
		s.debateTotal++
		if pred == "none" {
			s.debateRejected++
		}
	}

	if pred == tc.Expected {
		s.correct++
	} else {
		t.Logf("MISS id=%d [%s] expected=%s got=%s (verdict=%+v) reply=%q",
			tc.ID, tc.Category, tc.Expected, pred, verdict, tc.ReplyBody)
	}
	if (tc.Expected == "positive" && pred == "negative") || (tc.Expected == "negative" && pred == "positive") {
		s.flips++
	}

	s.pos.record(tc.Expected == "positive", pred == "positive")
	s.neg.record(tc.Expected == "negative", pred == "negative")
}

type evalClassStats struct {
	tp, fp, fn int
}

func (s *evalClassStats) record(expected, predicted bool) {
	switch {
	case expected && predicted:
		s.tp++
	case predicted:
		s.fp++
	case expected:
		s.fn++
	}
}

func evalReactions(t *testing.T, client *Client, reactions []reactionFixture) {
	t.Helper()
	var maeSum float64
	var polOK int
	var lats []time.Duration

	for _, tc := range reactions {
		t0 := time.Now()
		sc, err := client.ScoreEmoji(t.Context(), tc.Emoji)
		if err != nil {
			t.Errorf("ScoreEmoji(%q): %v", tc.Emoji, err)
			continue
		}
		lats = append(lats, time.Since(t0))
		maeSum += math.Abs(float64(sc - tc.ExpectedScore))

		pol := "neutral"
		if sc >= 3 {
			pol = "positive"
		} else if sc <= -3 {
			pol = "negative"
		}
		if pol == tc.ExpectedPolarity {
			polOK++
		} else {
			t.Logf("EMOJI MISS %s expected=%s(%d) got=%s(%d)", tc.Emoji, tc.ExpectedPolarity, tc.ExpectedScore, pol, sc)
		}
	}

	slices.Sort(lats)
	var p50 time.Duration
	if len(lats) > 0 {
		p50 = lats[len(lats)/2]
	}
	t.Logf("REACTIONS model=%s mae=%.2f polarity=%.1f%% (%d/%d) p50=%s",
		client.Model(), maeSum/float64(len(reactions)), float64(polOK)*100/float64(len(reactions)), polOK, len(reactions), p50.Round(time.Millisecond))
}

func (s evalClassStats) prf() (p, r, f1 float64) {
	if s.tp+s.fp > 0 {
		p = float64(s.tp) / float64(s.tp+s.fp)
	}
	if s.tp+s.fn > 0 {
		r = float64(s.tp) / float64(s.tp+s.fn)
	}
	if p+r > 0 {
		f1 = 2 * p * r / (p + r)
	}
	return p, r, f1
}
