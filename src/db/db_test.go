package db

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/tg"
)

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
