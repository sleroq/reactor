package db

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func migratedSupportDB(t *testing.T) *sql.DB {
	t.Helper()
	database, err := SetupDBAt(filepath.Join(t.TempDir(), "support.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	if _, err := database.Exec(`ALTER TABLE post_support DROP COLUMN thresholdReachedAt;
 ALTER TABLE post_support DROP COLUMN decisionRepliesBonus;
 INSERT INTO post_support(chatId,groupedId,singleId,scoutIds,decidedAt) VALUES(10,0,9,'[]',15)`); err != nil {
		t.Fatal(err)
	}
	if err := SetupDeliveries(database); err != nil {
		t.Fatal(err)
	}

	return database
}

func TestSupportFrozenOnQueue(t *testing.T) {
	database := migratedSupportDB(t)
	_, err := database.Exec(`INSERT INTO messages(chatId,id,userId,sentDate,withPhoto,body)
 VALUES(10,1,2,CURRENT_TIMESTAMP,0,'post')`)
	if err != nil {
		t.Fatal(err)
	}

	check := func(want, wantBonus sql.NullInt64) {
		t.Helper()
		var got, bonus sql.NullInt64
		const query = `SELECT thresholdReachedAt,decisionRepliesBonus FROM post_support WHERE chatId=10 AND singleId=1`
		if err := database.QueryRow(query).Scan(&got, &bonus); err != nil {
			t.Fatal(err)
		}
		if bonus != wantBonus {
			t.Fatalf("decisionRepliesBonus = %v, want %v", bonus, wantBonus)
		}
		if got != want {
			t.Fatalf("thresholdReachedAt = %v, want %v", got, want)
		}
	}

	msg := Message{ChatID: 10, ID: 1}
	r := Rating{ChatID: msg.ChatID, MessageID: msg.ID, EvaluatedAt: 20,
		Support: Support{ScoutIDs: []int64{7}, ThresholdReachedAt: 15}}
	if err := SaveRating(database, r); err != nil {
		t.Fatal(err)
	}
	check(sql.NullInt64{}, sql.NullInt64{})

	for _, at := range []int64{25, 35} {
		r.EvaluatedAt = at + 5
		r.Support.ThresholdReachedAt = at
		deliveries, err := QueueDeliveries(database, msg, []string{"channel:99"}, r)
		if err != nil || len(deliveries) != 1 {
			t.Fatalf("queue: %v, %v", deliveries, err)
		}
		check(sql.NullInt64{Int64: 25, Valid: true}, sql.NullInt64{Valid: true})
		r.RepliesBonus = 3
	}

	if err := SaveRating(database, r); err != nil {
		t.Fatal(err)
	}
	check(sql.NullInt64{Int64: 25, Valid: true}, sql.NullInt64{Valid: true})
}

func TestHistoricalDecisionRepliesBonusUnknown(t *testing.T) {
	database := migratedSupportDB(t)
	var bonus sql.NullInt64
	if err := database.QueryRow(`SELECT decisionRepliesBonus FROM post_support WHERE chatId=10 AND singleId=9`).Scan(&bonus); err != nil {
		t.Fatal(err)
	}
	if bonus.Valid {
		t.Fatalf("historical bonus = %d, want NULL", bonus.Int64)
	}
}

func TestAlbumDecisionRepliesBonus(t *testing.T) {
	database := migratedSupportDB(t)
	_, err := database.Exec(`INSERT INTO messages(chatId,id,groupedId,userId,sentDate,withPhoto,body)
 VALUES(10,1,42,2,CURRENT_TIMESTAMP,1,'post'),(10,2,42,2,CURRENT_TIMESTAMP,1,'')`)
	if err != nil {
		t.Fatal(err)
	}

	msg := Message{ChatID: 10, GroupedID: 42, ID: 2}
	r := Rating{ChatID: 10, GroupedID: 42, MessageID: 1, EvaluatedAt: 20,
		Support: Support{ScoutIDs: []int64{7}}, RepliesBonus: 2}
	queue := func() Delivery {
		t.Helper()
		deliveries, err := QueueDeliveries(database, msg, []string{"channel:99"}, r)
		if err != nil || len(deliveries) != 1 {
			t.Fatalf("queue: %v, %v", deliveries, err)
		}
		return deliveries[0]
	}
	queue()
	msg.ID = 1
	r.EvaluatedAt, r.RepliesBonus = 30, 4
	if err := CompleteDelivery(database, queue(), 99, []int{101, 102}); err != nil {
		t.Fatal(err)
	}
	r.EvaluatedAt, r.RepliesBonus = 40, 6
	if err := SaveRating(database, r); err != nil {
		t.Fatal(err)
	}
	var frozen, latest int
	err = database.QueryRow(`SELECT s.decisionRepliesBonus,r.repliesBonus
 FROM post_support s JOIN message_ratings r USING(chatId,groupedId)
 WHERE s.chatId=10 AND s.groupedId=42 AND s.singleId=0 AND r.messageId=1`).Scan(&frozen, &latest)
	if err != nil {
		t.Fatal(err)
	}
	if frozen != 2 || latest != 6 {
		t.Fatalf("decision bonus = %d, latest = %d; want 2 and 6", frozen, latest)
	}
}
