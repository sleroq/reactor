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
