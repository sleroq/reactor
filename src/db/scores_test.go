package db

import (
	"database/sql"
	"maps"
	"strings"
	"testing"
	"time"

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

	checkPhraseCounts(t, database, "недооц", 5, 0, 0)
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

func checkPhraseCounts(t *testing.T, database *sql.DB, phrase string, wantPos, wantNeg, wantNone int) {
	t.Helper()
	var pos, neg, none int
	const query = `SELECT posCount,negCount,noneCount FROM phrase_fallbacks WHERE phrase=?`
	if err := database.QueryRow(query, phrase).Scan(&pos, &neg, &none); err != nil {
		t.Fatal(err)
	}
	if pos != wantPos || neg != wantNeg || none != wantNone {
		t.Fatalf("%q counts = (%d, %d, %d), want (%d, %d, %d)", phrase, pos, neg, none, wantPos, wantNeg, wantNone)
	}
}

func migratedReplyDatabase(t *testing.T) *sql.DB {
	t.Helper()
	t.Chdir(t.TempDir())
	old, err := sql.Open("sqlite3", "reactor.db")
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`CREATE TABLE reply_scores (
		chatId INTEGER, messageId INTEGER, parentId INTEGER, score INTEGER, model TEXT, scoredAt INTEGER,
		PRIMARY KEY(chatId,messageId));
		INSERT INTO reply_scores VALUES(10,4,1,-4,'old',1);
		CREATE TABLE phrase_fallbacks (phrase TEXT PRIMARY KEY, posCount INTEGER, negCount INTEGER,
			noneCount INTEGER, posSum INTEGER, negSum INTEGER, updatedAt INTEGER);
		INSERT INTO phrase_fallbacks VALUES('test',0,10,0,0,-40,1);`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	database, err := SetupDB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func TestReplyScoreMigrationAndUpgrade(t *testing.T) {
	database := migratedReplyDatabase(t)
	entries, err := LoadParentReplyEntries(database, 10, 1)
	legacy := ReplyScoreEntry{Score: -4, Model: "old", PromptVersion: 1}
	if err != nil || entries[4] != legacy {
		t.Fatalf("migrated entries: %+v, %v", entries, err)
	}
	v2 := ReplyScore{ChatID: 10, MessageID: 4, ParentID: 1, Score: 7, Phrase: "test",
		Label: "positive", Confidence: "high", Reason: "praise", Model: "new", PromptVersion: 2}
	stale := v2
	stale.Score, stale.PromptVersion = -4, 1
	if err := SaveReplyScores(database, []ReplyScore{v2, v2, stale}); err != nil {
		t.Fatal(err)
	}
	if err := setupScores(database); err != nil {
		t.Fatal(err)
	}
	entries, err = GetReplyEntriesForRange(database, 10, 0, 1)
	want := ReplyScoreEntry{
		Score: 7, Label: "positive", Confidence: "high", Reason: "praise", Model: "new", PromptVersion: 2,
	}
	if err != nil || entries[4] != want {
		t.Fatalf("upgraded entries: %+v, %v", entries, err)
	}
	checkPhraseCounts(t, database, "test", 1, 0, 0)
}

func TestRefusedReplyCanBeReplacedAtSameVersion(t *testing.T) {
	database := reactionDatabase(t)
	s := ReplyScore{ChatID: 10, MessageID: 2, ParentID: 1, Model: "refused", Phrase: "test", PromptVersion: 2}
	if err := SaveReplyScores(database, []ReplyScore{s}); err != nil {
		t.Fatal(err)
	}
	s.Model, s.Score = "new", 6
	if err := SaveReplyScores(database, []ReplyScore{s}); err != nil {
		t.Fatal(err)
	}
	checkPhraseCounts(t, database, "test", 1, 0, 0)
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
	pairs, err := UnscoredReplies(database, 10, 10, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 1 || pairs[0].ReplyID != 5 {
		t.Fatalf("got %+v, want only reply 5", pairs)
	}
	pairs, err = UnscoredReplies(database, 10, 10, 5, 1)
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
		scored, remaining, err := CountReplyBackfill(database, tc.ids, 0)
		if err != nil || scored != tc.want || remaining != tc.want {
			t.Fatalf("chats %v scored %d remaining %d err %v", tc.ids, scored, remaining, err)
		}
	}
}

func TestReplyBackfillPromptVersion(t *testing.T) {
	database := replyBackfillDatabase(t)
	check := func(wantScored, wantRemaining int64, wantBefore5 int) {
		t.Helper()
		scored, remaining, err := CountReplyBackfill(database, []int64{10}, 2)
		if err != nil || scored != wantScored || remaining != wantRemaining {
			t.Fatalf("scored %d remaining %d err %v", scored, remaining, err)
		}
		pairs, err := UnscoredReplies(database, 10, 10, 5, 2)
		if err != nil || len(pairs) != wantBefore5 {
			t.Fatalf("before 5: %v %v", pairs, err)
		}
	}
	check(0, 2, 1)
	score := ReplyScore{ChatID: 10, ParentID: 1, MessageID: 4, PromptVersion: 2}
	if err := SaveReplyScores(database, []ReplyScore{score}); err != nil {
		t.Fatal(err)
	}
	check(1, 1, 0)
}

func TestReplyScoreRangesFollowParent(t *testing.T) {
	database := replyBackfillDatabase(t)
	// The reply (ID 4, timestamp 103) falls outside both parent windows.
	check := func(score int) {
		t.Helper()
		want := map[int]int{4: score}
		byID, err := GetReplyScoresForRange(database, 10, 0, 1)
		if err != nil || !maps.Equal(byID, want) {
			t.Fatalf("parent ID window: %v, %v; want %v", byID, err, want)
		}
		byDate, err := GetReplyScoresForMessagesBetween(database, 10, time.Unix(100, 0), time.Unix(101, 0))
		if err != nil || !maps.Equal(byDate, want) {
			t.Fatalf("parent date window: %v, %v; want %v", byDate, err, want)
		}
	}
	check(8)
	upgrade := ReplyScore{ChatID: 10, ParentID: 1, MessageID: 4, Score: 12, Label: "praise_strong", PromptVersion: 2}
	if err := SaveReplyScores(database, []ReplyScore{upgrade}); err != nil {
		t.Fatal(err)
	}
	check(12)
}

func TestRatingInputsForParents(t *testing.T) {
	database := replyBackfillDatabase(t)
	ids := []int{1, 1, 5}
	messages, err := GetMessagesByIDs(database, 10, ids)
	if err != nil || len(messages) != 2 || messages[0].ID != 1 || messages[1].ID != 5 {
		t.Fatalf("messages: %+v, %v", messages, err)
	}
	replies, err := GetRepliesForParents(database, 10, ids)
	if err != nil || len(replies) != 4 {
		t.Fatalf("replies: %+v, %v", replies, err)
	}
}

func TestReactionsForParents(t *testing.T) {
	database := replyBackfillDatabase(t)
	for _, id := range []int{1, 2} {
		reaction := Reaction{ChatID: 10, UserID: 30, MessageID: id, Emoticon: "👍"}
		if err := SaveReaction(database, reaction); err != nil {
			t.Fatal(err)
		}
		if err := SaveReactionContextScore(database, 10, id, "👍", 6, "good", "model"); err != nil {
			t.Fatal(err)
		}
	}
	ids := []int{1, 1, 5}
	reactions, err := GetReactionsForParents(database, 10, ids)
	if err != nil || len(reactions) != 1 || reactions[0].MessageID != 1 {
		t.Fatalf("reactions: %+v, %v", reactions, err)
	}
	contexts, err := GetReactionContextScoresForParents(database, 10, ids)
	if err != nil || len(contexts) != 1 || contexts[1]["👍"].Score != 6 {
		t.Fatalf("contexts: %+v, %v", contexts, err)
	}
}

func TestReplyEntriesForParents(t *testing.T) {
	database := replyBackfillDatabase(t)
	entries, err := GetReplyEntriesForParents(database, 10, []int{1, 5})
	if err != nil || len(entries) != 1 || entries[4].Score != 8 || entries[4].PromptVersion != 1 {
		t.Fatalf("entries: %+v, %v", entries, err)
	}
	between, err := GetReplyEntriesForMessagesBetween(database, 10, time.Unix(100, 0), time.Unix(101, 0))
	if err != nil || !maps.Equal(between, entries) {
		t.Fatalf("between: %+v, %v", between, err)
	}
}

func TestReplyBackfillPlans(t *testing.T) {
	database := reactionDatabase(t)
	for _, tc := range []struct {
		name, query string
		args        []any
	}{
		{"CountReplyBackfill", countReplyBackfillQuery(3), []any{2, 10, 20, 30}},
		{"UnscoredReplies", unscoredRepliesQuery, []any{2, 10, 100, 10}},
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
