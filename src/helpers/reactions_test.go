package helpers

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestAsReactionsSignedPeers(t *testing.T) {
	emoji := &tg.ReactionEmoji{Emoticon: "👍"}
	reactions, err := AsReactions([]tg.MessagePeerReaction{
		{PeerID: &tg.PeerUser{UserID: 7}, Reaction: emoji},
		{PeerID: &tg.PeerChannel{ChannelID: 7}, Reaction: emoji},
		{PeerID: &tg.PeerChat{ChatID: 42}, Reaction: emoji},
	}, nil, 10, 1)
	if err != nil || len(reactions) != 3 {
		t.Fatalf("reactions: %+v, %v", reactions, err)
	}
	for i, want := range []int64{7, -7, -42} {
		if reactions[i].UserID != want {
			t.Errorf("reaction %d: got ID %d, want %d", i, reactions[i].UserID, want)
		}
	}
}

func TestReactionPositivityNormalizesVariationSelector(t *testing.T) {
	for _, tc := range []struct {
		emoji string
		want  int
	}{
		{"💩", -9}, {"🤡", -7}, {"😢", -5}, {"💔", -6}, {"🌚", -1}, {"❤️‍🔥", 10},
		{"✍", 2},
		{"✍️", 2},
		{"⚡", 6},
		{"⚡️", 6},
		{"❤️", 9},
		{"❤", 9},
		{"🤷‍♀️", 1},
		{"🤷\u200d♀", 1},
	} {
		got, err := ReactionPositivity(tc.emoji)
		if err != nil || got != tc.want {
			t.Errorf("ReactionPositivity(%q) = %d, %v; want %d", tc.emoji, got, err, tc.want)
		}
	}
}

func TestIgnorePaidReaction(t *testing.T) {
	paid := tg.MessagePeerReaction{Reaction: &tg.ReactionPaid{}}
	got, err := AsReactions([]tg.MessagePeerReaction{paid}, nil, 10, 1)
	if err != nil || len(got) != 0 {
		t.Fatalf("paid reaction: %+v, %v", got, err)
	}
}

func TestContextDependentEmoji(t *testing.T) {
	for _, e := range []string{"😭️", "😢", "💔", "💀", "😨", "😱", "🤯", "🌚", "🗿"} {
		if !IsContextDependentEmoji(e) {
			t.Errorf("missing %s", e)
		}
	}
	if IsContextDependentEmoji("🔥") {
		t.Fatal("fire is not contextual")
	}
}

func TestIsPositiveReplyFixes(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{"Я", true},
		{"я!", true},
		{"я не понял ты даун или нет", false},
		{"сукаааа", true},
		{"Ахахах", true},
		{"норм", false},
		{"Ор", true},
		{"недооц", true},
		{"/q", false},
	} {
		if got := IsPositiveReply(tc.body); got != tc.want {
			t.Errorf("IsPositiveReply(%q) = %v, want %v", tc.body, got, tc.want)
		}
	}
}

func TestNormalizeShortPhrase(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"Ахахахааа!!!", "ахахахаа"},
		{"  Орррр ", "орр"},
		{"++", "++"},
		{"а.а!а  \t ББб", "аа бб"},
		{"/q", ""},
		{"это слишком длинное сообщение для кэша", ""},
	} {
		if got := NormalizeShortPhrase(tc.in); got != tc.want {
			t.Errorf("NormalizeShortPhrase(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
