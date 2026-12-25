package monitor

import (
	"maps"
	"testing"
	"time"

	"github.com/sleroq/reactor/src/db"
)

func TestVoterDayEmojis(t *testing.T) {
	days := make(voterDays)
	sent := time.Date(2024, 3, 10, 21, 0, 0, 0, time.UTC)
	reaction := db.Reaction{UserID: 8, SentDate: sent, Emoticon: "😭️"}
	scores := scoreContext{contextScores: map[string]db.EmojiScoreEntry{"😭": {Score: 7}},
		customScores: map[int64]db.EmojiScoreEntry{123: {Score: -6}},
	}
	custom := db.Reaction{UserID: 8, SentDate: sent, Emoticon: "👍", DocumentID: 123}
	scoreReactions([]db.Reaction{reaction, custom}, time.Time{}, scores, days.reaction)
	scoreReactions([]db.Reaction{reaction}, time.Time{}, scores, days.reaction)
	scores.contextScores["😭"] = db.EmojiScoreEntry{Score: -8}
	scoreReactions([]db.Reaction{reaction}, time.Time{}, scores, days.reaction)
	scoreReactions([]db.Reaction{custom}, time.Time{}, scores, days.reaction)

	day := days[voterKey{"2024-03-11", 8}]
	if day == nil {
		t.Fatal("missing voter day at Moscow midnight")
	}
	if !maps.Equal(day.PositiveEmojis, map[string]int{"😭️": 2}) || !maps.Equal(day.CritiqueEmojis, map[string]int{"😭️": 1, "custom:123": 1}) {
		t.Fatalf("positive: %v, critique: %v", day.PositiveEmojis, day.CritiqueEmojis)
	}
}
