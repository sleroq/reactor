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

	if _, err := database.Exec(`ALTER TABLE post_support DROP COLUMN thresholdReachedAt`); err != nil {
		t.Fatal(err)
	}
	if err := SetupDeliveries(database); err != nil {
		t.Fatal(err)
	}

	return database
}

func TestThresholdReachedAtFrozenOnQueue(t *testing.T) {
	database := migratedSupportDB(t)
	_, err := database.Exec(`INSERT INTO messages(chatId,id,userId,sentDate,withPhoto,body)
 VALUES(10,1,2,CURRENT_TIMESTAMP,0,'post')`)
	if err != nil {
		t.Fatal(err)
	}

	check := func(want sql.NullInt64) {
		t.Helper()
		var got sql.NullInt64
		if err := database.QueryRow(`SELECT thresholdReachedAt FROM post_support WHERE chatId=10 AND singleId=1`).Scan(&got); err != nil {
			t.Fatal(err)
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
	check(sql.NullInt64{})

	for _, at := range []int64{25, 35} {
		r.EvaluatedAt = at + 5
		r.Support.ThresholdReachedAt = at
		deliveries, err := QueueDeliveries(database, msg, []string{"channel:99"}, r)
		if err != nil || len(deliveries) != 1 {
			t.Fatalf("queue: %v, %v", deliveries, err)
		}
		check(sql.NullInt64{Int64: 25, Valid: true})
	}

	if err := SaveRating(database, r); err != nil {
		t.Fatal(err)
	}
	check(sql.NullInt64{Int64: 25, Valid: true})
}
