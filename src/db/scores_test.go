package db

import (
	"database/sql"
	"maps"
	"strings"
	"testing"

	"github.com/gotd/td/tg"
)

func TestReplyScoresAndPhraseFallbackConsensus(t *testing.T) {
	database := reactionDatabase(t)

	var batch []ReplyScore
	wantScores := make(map[int]int)
	for _, group := range []struct {
		phrase string
		scores [5]int
	}{
		{"недооц", [5]int{9, 8, 8, 8, 8}},
		{"пиздец", [5]int{8, 0, 8, 0, 8}},
		{"норм", [5]int{}},
	} {
		for _, score := range group.scores {
			id := len(batch) + 1
			entry := ReplyScore{
				ChatID: 10, MessageID: id, ParentID: 100,
				Score: score, Model: "hy4-flash", Phrase: group.phrase,
			}
			batch = append(batch, entry)
			wantScores[id] = score
		}
	}

	if err := SaveReplyScores(database, batch); err != nil {
		t.Fatal(err)
	}
	// Saving the same messages again must not double-count phrase stats.
	if err := SaveReplyScores(database, batch); err != nil {
		t.Fatal(err)
	}

	got, err := GetReplyScoresForParent(database, 10, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, wantScores) {
		t.Fatalf("unexpected reply scores: %+v", got)
	}

	fallbacks, err := LoadPhraseFallbacks(database)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"недооц": 8, "норм": 0}
	if !maps.Equal(fallbacks, want) {
		t.Fatalf("phrase fallbacks = %v, want %v", fallbacks, want)
	}
}

func TestEmojiScoresPreserveManualOverride(t *testing.T) {
	database := reactionDatabase(t)

	if err := SaveEmojiScore(database, "💀", -5, "model"); err != nil {
		t.Fatal(err)
	}
	if err := SaveEmojiScore(database, "💀", 4, "manual"); err != nil {
		t.Fatal(err)
	}
	if err := SaveEmojiScore(database, "💀", -9, "model"); err != nil {
		t.Fatal(err)
	}

	scores, err := LoadEmojiScores(database)
	if err != nil {
		t.Fatal(err)
	}
	if scores["💀"] != 4 {
		t.Fatalf("manual override lost: got %d, want 4", scores["💀"])
	}
}

func TestEditedMessageInvalidatesReactionContext(t *testing.T) {
	database := reactionDatabase(t)
	msg, err := SaveMessage(&tg.Message{ID: 1, Message: "a joke"}, 10, database)
	if err != nil {
		t.Fatal(err)
	}
	for _, chat := range []int64{10, 20} {
		if err := SaveReactionContextScore(database, chat, 1, "😭", 6, "laughing at joke", "test"); err != nil {
			t.Fatal(err)
		}
	}
	msg.Body = "bad news"
	if err := UpdateMessageBody(database, msg); err != nil {
		t.Fatal(err)
	}
	for chat, want := range map[int64]int{10: 0, 20: 1} {
		got, err := GetReactionContextScoresForParent(database, chat, 1)
		if err != nil || len(got) != want {
			t.Errorf("chat %d: %+v %v", chat, got, err)
		}
	}
}

func replyBackfillDatabase(t *testing.T) *sql.DB {
	t.Helper()
	database := reactionDatabase(t)

	parent := &tg.Message{ID: 1, Date: 100, FromID: &tg.PeerUser{UserID: 10}, Message: "meme"}
	if _, err := SaveMessage(parent, 10, database); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*tg.Message{
		{ID: 2, Date: 101, FromID: &tg.PeerUser{UserID: 10}, ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 1}, Message: "self reply"},
		{ID: 3, Date: 102, FromID: &tg.PeerUser{UserID: 20}, ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 1}, Message: "/r"},
		{ID: 4, Date: 103, FromID: &tg.PeerUser{UserID: 20}, ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 1}, Message: "ор"},
		{ID: 5, Date: 104, FromID: &tg.PeerUser{UserID: 30}, ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 1}, Message: "кринж"},
	} {
		if _, err := SaveMessage(m, 10, database); err != nil {
			t.Fatal(err)
		}
	}
	if err := SaveReplyScores(database, []ReplyScore{{ChatID: 10, MessageID: 4, ParentID: 1, Score: 8, Model: "hy4-flash"}}); err != nil {
		t.Fatal(err)
	}

	return database
}

func TestUnscoredRepliesSkipsSelfCommandsAndScored(t *testing.T) {
	database := replyBackfillDatabase(t)
	pairs, err := UnscoredReplies(database, 10, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 1 || pairs[0].ReplyID != 5 {
		t.Fatalf("got %+v, want only reply 5", pairs)
	}
	pairs, err = UnscoredReplies(database, 10, 10, 5)
	if err != nil || len(pairs) != 0 {
		t.Fatalf("before 5: %v %v", pairs, err)
	}
}

func TestCountReplyBackfill(t *testing.T) {
	database := replyBackfillDatabase(t)
	for _, tc := range []struct {
		ids  []int64
		want int64
	}{{[]int64{10, 20}, 1}, {[]int64{20}, 0}, {nil, 0}} {
		scored, remaining, err := CountReplyBackfill(database, tc.ids)
		if err != nil || scored != tc.want || remaining != tc.want {
			t.Fatalf("chats %v scored %d remaining %d err %v", tc.ids, scored, remaining, err)
		}
	}
}

func TestReplyBackfillPlans(t *testing.T) {
	database := reactionDatabase(t)
	for _, tc := range []struct {
		name, query string
		args        []any
	}{
		{"CountReplyBackfill", countReplyBackfillQuery(3), []any{10, 20, 30}},
		{"UnscoredReplies", unscoredRepliesQuery, []any{10, 100, 10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := database.Query("EXPLAIN QUERY PLAN "+tc.query, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rows.Close() }()
			var plan string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				plan += detail + "\n"
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			reply := strings.Index(plan, "r USING INDEX messages_chat_reply_id")
			parent := strings.Index(plan, "SEARCH p USING INDEX sqlite_autoindex_messages_1 (id=? AND chatId=?)")
			if reply < 0 || parent <= reply || strings.Contains(plan, "TEMP B-TREE") {
				t.Fatalf("expected indexed replies before parent PK lookups without a temporary sort:\n%s", plan)
			}
		})
	}
}
