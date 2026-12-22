package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/tg"
)

func TestRatingBreakdownMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	createLegacyRatings(t, path)

	var want RatingBreakdown
	for i := range 2 {
		database, err := SetupDBAt(path)
		if err != nil {
			t.Fatal(err)
		}
		var b RatingBreakdown
		err = database.QueryRow(`SELECT negativeReplies,repliesPos,repliesNeg,critiqueNeg,sympathyNeg,paidStars
 FROM message_ratings WHERE chatId=10 AND messageId=1 AND peakScore=42 AND lastThreshold=31`).Scan(
			&b.NegativeReplies, &b.RepliesPos, &b.RepliesNeg, &b.CritiqueNeg, &b.SympathyNeg, &b.PaidStars)
		if err != nil || b != want {
			t.Fatalf("migration %d: %+v %v, want %+v", i, b, err, want)
		}

		if i == 0 {
			want = RatingBreakdown{
				NegativeReplies: 1, RepliesPos: 8, RepliesNeg: -8,
				CritiqueNeg: -6, SympathyNeg: -2, PaidStars: 4,
			}
			rating := Rating{ChatID: 10, MessageID: 1, Category: "text", Threshold: new(31), RatingBreakdown: want}
			rating.Score, rating.ReactionsPos, rating.ReactionsNeg, rating.PositiveReplies = 8, 16, -8, 1
			if err := SaveRating(database, rating); err != nil {
				t.Fatal(err)
			}
		}
		if err := database.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func createLegacyRatings(t *testing.T, path string) {
	t.Helper()
	legacy, err := openSQLite(path, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`CREATE TABLE message_ratings (
 chatId INTEGER, messageId INTEGER, groupedId INTEGER, category TEXT, peakScore INTEGER, lastScore INTEGER,
 lastThreshold INTEGER, reactionsPos INTEGER, reactionsNeg INTEGER, positiveReplies INTEGER, repliesBonus INTEGER,
 stopWordPenalty INTEGER, evaluatedAt INTEGER, PRIMARY KEY(chatId,messageId));
 INSERT INTO message_ratings VALUES(10,1,0,'text',42,30,31,30,0,0,0,0,1)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestReadOnlySnapshotDoesNotBlockWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats ? test.db")
	writer, err := SetupDBAt(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	reader, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()

	tx, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	checkSQLiteSettings(t, writer, tx)

	var count int
	const query = `SELECT count(*) FROM messages`
	if err := tx.QueryRow(query).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveMessage(&tg.Message{ID: 1}, 10, writer); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(query).Scan(&count); err != nil || count != 0 {
		t.Fatalf("snapshot changed: %d %v", count, err)
	}
}

func checkSQLiteSettings(t *testing.T, writer *sql.DB, tx *sql.Tx) {
	t.Helper()
	var mode string
	var syncMode, timeout int
	const settings = `SELECT journal_mode,synchronous,timeout FROM pragma_journal_mode,pragma_synchronous,pragma_busy_timeout`
	if err := writer.QueryRow(settings).Scan(&mode, &syncMode, &timeout); err != nil || mode != "wal" || syncMode != 1 || timeout != 5000 {
		t.Fatalf("writer %q %d %d %v", mode, syncMode, timeout, err)
	}
	var queryOnly int
	if err := tx.QueryRow(`SELECT query_only,timeout FROM pragma_query_only,pragma_busy_timeout`).Scan(&queryOnly, &timeout); err != nil || queryOnly != 1 || timeout != 5000 {
		t.Fatalf("reader %d %d %v", queryOnly, timeout, err)
	}
}

func TestHistoryMigrationDoesNotHoldFutureOutages(t *testing.T) {
	database := reactionDatabase(t)
	now := time.Now().Truncate(time.Second)
	oldest := now.Add(-30 * 24 * time.Hour)
	legacy, err := SaveMessage(&tg.Message{ID: 1, Date: int(oldest.Unix())}, 10, database)
	if err != nil {
		t.Fatal(err)
	}
	if err := InitHistory(database, 10, now.Add(-72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	p, err := NextPage(database, 10, false)
	if err != nil || p.Since != oldest.Unix() {
		t.Fatalf("wrong history boundary: %v %v", p, err)
	}
	if held, err := HoldHistorical(database, legacy, 42); !held || err != nil {
		t.Fatalf("legacy: %v %v", held, err)
	}

	// Restart after a week offline. A post made today is still eligible.
	if err := InitHistory(database, 10, now.Add(4*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	missed := Message{ChatID: 10, ID: 2, SentDate: now}
	if held, err := HoldHistorical(database, missed, 42); held || err != nil {
		t.Fatalf("missed post: %v %v", held, err)
	}
}

func TestWorkStatsClassifyRatingsAtDueTime(t *testing.T) {
	database := reactionDatabase(t)
	now := time.Now().Truncate(time.Second)
	for id, age := range []time.Duration{48 * time.Hour, 2 * time.Hour} {
		msg, err := SaveMessage(&tg.Message{ID: id + 1, Date: int(now.Add(-age).Unix())}, 10, database)
		if err != nil {
			t.Fatal(err)
		}
		if err := FinishRating(database, msg, now.Add(-time.Duration(3-id)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	stats, err := ReadWorkStats(database, 10, time.Hour)
	if err != nil || stats.LiveDue != now.Add(-2*time.Hour).Unix() {
		t.Fatalf("old live rating was lost or historical rating counted: %+v %v", stats, err)
	}
}

func TestHistoryProgressMigration(t *testing.T) {
	database := reactionDatabase(t)
	now := time.Now().Unix()
	if _, err := database.Exec("INSERT INTO history_pages VALUES(10,0,800,unixepoch()-72000)"); err != nil {
		t.Fatal(err)
	}
	// Upgrade with an existing backfill: seed progress once without losing its age.
	if err := setupWork(database); err != nil {
		t.Fatal(err)
	}
	stats, err := ReadWorkStats(database, 10, time.Hour)
	if err != nil || stats.HistoryAdvanced < now || stats.PendingIDs != 799 {
		t.Fatalf("initial: %+v %v", stats, err)
	}
	if _, err := database.Exec("UPDATE history_progress SET advanced=42"); err != nil {
		t.Fatal(err)
	}
	if err := setupWork(database); err != nil {
		t.Fatal(err)
	}
	if restarted, err := ReadWorkStats(database, 10, time.Hour); err != nil || restarted.HistoryAdvanced != 42 {
		t.Fatalf("restart reset progress: %+v %v", restarted, err)
	}
}

func TestOnlyBackfillAdvancesHistoryProgress(t *testing.T) {
	database := reactionDatabase(t)
	stats := func() WorkStats {
		t.Helper()
		s, err := ReadWorkStats(database, 10, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if _, err := database.Exec("INSERT INTO history_pages VALUES(10,0,800,42)"); err != nil {
		t.Fatal(err)
	}
	if err := AdvancePage(database, 10, HistoryPage{After: 901}, 902, 902); err != nil {
		t.Fatal(err)
	}
	if poll := stats(); poll.HistoryAdvanced != 0 {
		t.Fatalf("head poll: %+v", poll)
	}
	if err := AdvancePage(database, 10, HistoryPage{Before: 800}, 799, 700); err != nil {
		t.Fatal(err)
	}
	advanced := stats()
	if advanced.HistoryStarted != 42 || advanced.HistoryAdvanced == 0 {
		t.Fatalf("progress: %+v", advanced)
	}
	if err := AdvancePage(database, 10, HistoryPage{Before: 700}, 0, 0); err != nil {
		t.Fatal(err)
	}
	if done := stats(); done != (WorkStats{}) {
		t.Fatalf("idle: %+v", done)
	}
}

func TestSingleConnectionConcurrentChatsAndScanError(t *testing.T) {
	t.Chdir(t.TempDir())
	database, err := SetupDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	if got := database.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("max connections = %d, want 1", got)
	}
	var writers sync.WaitGroup
	for id := range 20 {
		writers.Go(func() {
			if err := SaveChat(&tg.Channel{ID: int64(id), AccessHash: 1}, database); err != nil {
				t.Error(err)
			}
		})
	}
	writers.Wait()
	// A malformed persisted value must not leave the sole connection checked out.
	_, err = database.Exec(`
		INSERT INTO reactions (chatId, messageId, userId, sentDate, flags, big)
		VALUES (1, 1, 'invalid', datetime('now'), 0, 0)
	`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := GetSavedReactions(database, 1, 1); err == nil {
		t.Fatal("expected scan error")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := database.PingContext(ctx); err != nil {
		t.Fatalf("connection leaked after scan error: %v", err)
	}
}
