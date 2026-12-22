package main

import (
	"strings"
	"testing"

	"github.com/gotd/td/telegram/message/entity"
	"github.com/gotd/td/telegram/message/styling"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/monitor"
)

func checkExplanation(t *testing.T, x monitor.RatingExplanation, want string) {
	t.Helper()
	var b entity.Builder
	if err := styling.Perform(&b, formatExplanation(x, "")...); err != nil {
		t.Fatal(err)
	}
	got, entities := b.Complete()
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	for _, unwanted := range []string{"•", "·", "model:", "hy4-flash", "https://t.me/"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("unexpected %q in explanation: %s", unwanted, got)
		}
	}
	checkStyles(t, entities)
}

func checkStyles(t *testing.T, entities []tg.MessageEntityClass) {
	t.Helper()
	var bold, code, italic bool
	for _, e := range entities {
		switch e.(type) {
		case *tg.MessageEntityBold:
			bold = true
		case *tg.MessageEntityCode:
			code = true
		case *tg.MessageEntityItalic:
			italic = true
		}
	}
	if !bold || !code || !italic {
		t.Errorf("missing formatting: bold=%t code=%t italic=%t", bold, code, italic)
	}
}

func TestCleanReason(t *testing.T) {
	want := strings.Repeat("я", 59) + "🙂"
	if got := cleanReason("context: " + want + "!"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestReplyLinks(t *testing.T) {
	for _, tc := range []struct {
		username string
		chatID   int64
		want     string
	}{
		{"", 123, "https://t.me/c/123/42"},
		{"reactor", 123, "https://t.me/reactor/42"},
		{"", 0, ""},
	} {
		x := monitor.RatingExplanation{ChatID: tc.chatID, Replies: []monitor.ReplyExplanation{
			{MessageID: 42, Snippet: "привет"}, {Snippet: "без ссылки"},
		}}
		var b entity.Builder
		if err := styling.Perform(&b, formatExplanation(x, tc.username)...); err != nil {
			t.Fatal(err)
		}
		plain, entities := b.Complete()
		if strings.Contains(plain, "https://t.me/") || !strings.HasSuffix(plain, "\n- “привет” 0\n- “без ссылки” 0") {
			t.Errorf("unexpected text: %q", plain)
		}
		var urls []string
		for _, e := range entities {
			if link, ok := e.(*tg.MessageEntityTextURL); ok {
				urls = append(urls, link.URL)
				if got := string([]rune(plain)[link.Offset : link.Offset+link.Length]); got != "“привет”" {
					t.Errorf("linked text: %q", got)
				}
			}
		}
		if strings.Join(urls, ",") != tc.want {
			t.Errorf("got links %v, want %q", urls, tc.want)
		}
	}
}

func TestFormatExplanation(t *testing.T) {
	x := monitor.RatingExplanation{Score: 18, Threshold: 20, Category: "photo",
		Reactions: []monitor.ReactionExplanation{
			{Emoji: "👍", Count: 1, Total: 8, Source: "table"},
			{Emoji: "👎", Count: 1, Total: -8, Source: "table"},
			{Emoji: "⭐", Count: 1, PaidStars: 4, Total: 16, Source: "paid"},
			{Emoji: "👤", Custom: true, Count: 1, Total: -7, Source: "custom model", Reason: "custom model: mocking clown grin"},
			{Emoji: "😭", Count: 2, Total: 12, Source: "context", Reason: "context: laughing at\nabsurd joke"},
		},
		Replies: []monitor.ReplyExplanation{
			{Snippet: "инсейн", Source: "model:hy4-flash", Points: 9, Delta: 2, Cap: 10},
			{Snippet: "кринж", Source: "model:beta", Points: -9, Delta: -9},
			{Snippet: "nice", Source: "model", Points: 3, Delta: 3},
			{Snippet: "ok", Points: 1, Delta: 1},
		},
	}
	checkExplanation(t, x, `18 / 20 - photo

Reactions +21
- ⭐×4 +16 — paid
- 👤×1 -7 — mocking clown grin
- 😭×2 +12 — laughing at absurd joke
- 👍×1 +8
- +1 more

Replies -3
- “инсейн” +9 → +2 (cap +10)
- “кринж” -9
- “nice” +3
- “ok” +1`)
}

func TestFormatExplanationWithStopWords(t *testing.T) {
	x := monitor.RatingExplanation{Score: 1, Threshold: 15, Category: "text",
		NeutralReplies: 2, SelfReplies: 1, StopWordCount: 1, StopWordPenalty: -10,
		Reactions: []monitor.ReactionExplanation{
			{Emoji: "❌", Custom: true, Count: 1, Total: -7, Source: "model"},
			{Custom: true, Count: 1, Source: "fallback"},
			{Emoji: "👌", Count: 1, Total: 5, Source: "manual"},
			{Emoji: "✨", Count: 1, Total: 2, Source: "fallback"},
		},
		Replies: []monitor.ReplyExplanation{
			{Snippet: "кек", Source: "regex", Points: 8, Delta: 2, Cap: 10},
			{Snippet: "сияние", Source: "phrase", Points: 6, Delta: 6},
			{Snippet: "wow", Source: "model:alpha", Points: 2, Delta: 2, Cap: 10},
			{Snippet: "hidden", Points: 1, Delta: 1},
		},
	}
	checkExplanation(t, x, `1 / 15 - text

Reactions 0
- ❌×1 -7 (custom)
- ?×1 0 (custom fallback)
- 👌×1 +5 (manual)
- ✨×1 +2 (fallback)

Replies +11 (2 neutral, 1 self, showing 3/4)
- “кек” +8 → +2 (cap +10, regex)
- “сияние” +6 (phrase)
- “wow” +2 → +2 (cap +10)

Stop words -10 (×1)`)
}
