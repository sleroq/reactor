package db

import (
	"database/sql"
	"slices"
	"testing"
	"time"
)

func TestIgnoredUserSeedOnce(t *testing.T) {
	database := reactionDatabase(t)
	bot := IgnoredUser{ID: 6791448319, Name: "Vian", Username: "V_an96bot"}
	users, err := IgnoredUsers(database)
	if err != nil || !slices.Equal(users, []IgnoredUser{bot}) {
		t.Fatalf("default ignored users: %+v, %v", users, err)
	}
	if err := SetUserIgnored(database, bot, false); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := SetupDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	ids, err := LoadIgnoredUserIDs(reopened)
	if err != nil || ids[bot.ID] {
		t.Fatalf("ignored users after reopening: %v, %v", ids, err)
	}
}

func TestIgnoredUserSeedDeletesExistingScores(t *testing.T) {
	database := replyBackfillDatabase(t)
	_, err := database.Exec(`DELETE FROM backfill_meta WHERE key='ignored-users:seed:v1';
		DROP TABLE ignored_users;
		UPDATE messages SET userId=6791448319 WHERE id=4;`)
	if err != nil {
		t.Fatal(err)
	}
	if err := setupIgnoredUsers(database); err != nil {
		t.Fatal(err)
	}
	scores, err := GetReplyScoresForParent(database, 10, 1)
	if err != nil || len(scores) != 0 {
		t.Fatalf("scores after seed: %v, %v", scores, err)
	}
}

func TestIgnoredUserKeepsNonEmptyNames(t *testing.T) {
	database := reactionDatabase(t)
	user := IgnoredUser{ID: 20, Name: "alice", Username: "alice20"}
	for _, update := range []IgnoredUser{{ID: 20, Name: user.Name}, {ID: 20, Username: user.Username}, {ID: 20}} {
		if err := SetUserIgnored(database, update, true); err != nil {
			t.Fatal(err)
		}
	}
	users, err := IgnoredUsers(database)
	if err != nil || len(users) != 2 || users[0] != user {
		t.Fatalf("ignored users: %+v, %v", users, err)
	}
}

func TestIgnoredUserExcludedFromBackfill(t *testing.T) {
	database := replyBackfillDatabase(t)
	if err := SetUserIgnored(database, IgnoredUser{ID: 20}, true); err != nil {
		t.Fatal(err)
	}
	scores, err := GetReplyScoresForParent(database, 10, 1)
	if err != nil || len(scores) != 0 {
		t.Fatalf("scores after ignoring user: %v, %v", scores, err)
	}
	pairs, err := UnscoredReplies(database, 10, 10, 0, 1)
	if err != nil || len(pairs) != 1 || pairs[0].ReplyID != 5 {
		t.Fatalf("unscored replies: %+v, %v", pairs, err)
	}
	scored, remaining, err := CountReplyBackfill(database, []int64{10}, 1)
	if err != nil || scored != 0 || remaining != 1 {
		t.Fatalf("scored %d remaining %d err %v", scored, remaining, err)
	}
}

func voterTx(t *testing.T, database *sql.DB) *sql.Tx {
	t.Helper()
	tx, err := database.Begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func TestIgnoredUserExcludedFromVoters(t *testing.T) {
	database := replyBackfillDatabase(t)
	for _, id := range []int64{20, 30} {
		reaction := Reaction{ChatID: 10, MessageID: 1, UserID: id, Emoticon: "👍"}
		if err := SaveReaction(database, reaction); err != nil {
			t.Fatal(err)
		}
	}
	if err := SetUserIgnored(database, IgnoredUser{ID: 20}, true); err != nil {
		t.Fatal(err)
	}
	// A classification in flight during /ignore must not leak into voter stats.
	if err := SaveReplyScores(database, []ReplyScore{
		{ChatID: 10, MessageID: 4, ParentID: 1, Score: 8, PromptVersion: 2},
		{ChatID: 10, MessageID: 5, ParentID: 1, Score: -4, PromptVersion: 2},
	}); err != nil {
		t.Fatal(err)
	}
	tx := voterTx(t, database)
	var reactors, repliers []int64
	err := VisitVoterReactions(t.Context(), tx, 10, func(rs []Reaction, _ map[string]EmojiScoreEntry) {
		for _, r := range rs {
			reactors = append(reactors, r.UserID)
		}
	})
	if err != nil || !slices.Equal(reactors, []int64{30}) {
		t.Fatalf("reactors: %v, %v", reactors, err)
	}
	err = VisitVoterReplies(t.Context(), tx, 10, func(_ time.Time, userID int64, _ int) {
		repliers = append(repliers, userID)
	})
	if err != nil || !slices.Equal(repliers, []int64{30}) {
		t.Fatalf("repliers: %v, %v", repliers, err)
	}
}

func TestVoterRepliesSkipLegacyMinusFour(t *testing.T) {
	database := replyBackfillDatabase(t)
	if err := SaveReplyScores(database, []ReplyScore{{ChatID: 10, MessageID: 5, ParentID: 1, Score: -4}}); err != nil {
		t.Fatal(err)
	}
	tx := voterTx(t, database)
	var scores []int
	err := VisitVoterReplies(t.Context(), tx, 10, func(_ time.Time, _ int64, score int) {
		scores = append(scores, score)
	})
	if err != nil || !slices.Equal(scores, []int{8}) {
		t.Fatalf("voter scores: %v, %v", scores, err)
	}
}

func TestAffectedParentsForUser(t *testing.T) {
	database := replyBackfillDatabase(t)
	_, err := database.Exec(`INSERT INTO message_ratings(chatId,messageId,category,peakScore,lastScore,evaluatedAt)
		VALUES(10,1,'text',1,1,1),(10,2,'text',1,1,1),(20,1,'text',1,1,1),(20,3,'text',1,1,1);
		INSERT INTO reactions(chatId,messageId,userId,sentDate,flags,big) VALUES
		(10,2,20,1,0,0),(10,2,20,1,0,0),(10,3,20,1,0,0),(20,3,20,1,0,0),(20,1,30,1,0,0);`)
	if err != nil {
		t.Fatal(err)
	}
	parents, err := AffectedParentsForUser(database, 20)
	if err != nil || len(parents) != 2 || !slices.Equal(parents[10], []int{1, 2}) || !slices.Equal(parents[20], []int{3}) {
		t.Fatalf("affected parents: %v, %v", parents, err)
	}
}
