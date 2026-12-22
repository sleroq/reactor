package main

import (
	"testing"

	"github.com/sleroq/reactor/src/monitor"
)

func TestFormatReactionReasons(t *testing.T) {
	groups := []monitor.ReactionExplanation{
		{Emoji: "👍", Count: 1, Total: 8, Source: "table"},
		{Emoji: "⭐", Count: 1, PaidStars: 4, Total: 16, Source: "paid"},
		{Emoji: "👤", Custom: true, Count: 1, Total: -7, Source: "custom model", Reason: "mocking clown grin"},
		{Emoji: "😭", Count: 2, Total: 12, Source: "context", Reason: "laughing at\nabsurd joke"},
	}
	want := "Reactions +29 · ⭐×4 +16 paid · 👤×1 -7 custom model: mocking clown grin" +
		" · 😭×2 +12 context: laughing at absurd joke · 1 more"
	if got := formatReactions(groups); got != want {
		t.Fatal(got)
	}
}

func TestFormatExplanation(t *testing.T) {
	x := monitor.RatingExplanation{Score: 18, Threshold: 20, Category: "photo",
		Reactions: []monitor.ReactionExplanation{{Emoji: "👍", Count: 2, Points: 8, Total: 16, Source: "table"}},
		Replies:   []monitor.ReplyExplanation{{Snippet: "инсейн", Source: "model:alpha", Points: 9, Delta: 2, Cap: 10}},
	}
	if got := formatExplanation(x); got != `18 / 20 · photo
Reactions +16 · 👍×2 +16 table
Replies +2
“инсейн” +9 → +2 (cap +10) · model:alpha` {
		t.Fatal(got)
	}
	x = monitor.RatingExplanation{Score: -6, Threshold: 15, Category: "text",
		NeutralReplies: 2, SelfReplies: 1, StopWordCount: 1, StopWordPenalty: -10,
		Reactions: []monitor.ReactionExplanation{{Emoji: "❌", Custom: true, Count: 1, Points: -7, Total: -7, Source: "model"}},
		Replies: []monitor.ReplyExplanation{
			{Snippet: "кринж", Source: "model:beta", Points: -9, Delta: -3, Cap: -10},
			{Snippet: "кек", Source: "regex", Points: 8, Delta: 8},
			{Snippet: "сияние", Source: "phrase", Points: 6, Delta: 6},
		},
	}
	if got := formatExplanation(x); got != `-6 / 15 · text
Reactions -7 · ❌×1 -7 custom model
Replies +11 · 2 neutral · 1 self · showing 2/3
“кринж” -9 → -3 (cap -10) · model:beta
“кек” +8 · regex
Stop words ×1: -10` {
		t.Fatal(got)
	}
}
