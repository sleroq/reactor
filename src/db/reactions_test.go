package db

import (
	"cmp"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/gotd/td/tg"
)

func reactionDatabase(t *testing.T) *sql.DB {
	t.Helper()
	t.Chdir(t.TempDir())
	database, err := SetupDB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func TestIgnoreLegacyPaidReactions(t *testing.T) {
	t.Chdir(t.TempDir())
	old, err := sql.Open("sqlite3", "reactor.db")
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`CREATE TABLE reactions (chatId INTEGER, messageId INTEGER, userId INTEGER, emoticon TEXT, documentId INTEGER, sentDate DATETIME, flags INTEGER, big INTEGER, paidStars INTEGER NOT NULL DEFAULT 0);
 INSERT INTO reactions VALUES (10,1,2,'⭐',0,CURRENT_TIMESTAMP,0,0,4),(10,1,2,'👍',0,CURRENT_TIMESTAMP,0,0,0)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		database, err := SetupDB()
		if err != nil {
			t.Fatal(err)
		}
		got, err := GetSavedReactions(database, 10, 1)
		if err != nil || len(got) != 1 || got[0].Emoticon != "👍" {
			t.Fatalf("pass %d: %+v %v", i, got, err)
		}
		if err := database.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSaveChatRefresh(t *testing.T) {
	database := reactionDatabase(t)

	for _, hash := range []int64{123, 456} {
		if err := SaveChat(&tg.Channel{ID: 10, AccessHash: hash}, database); err != nil {
			t.Fatal(err)
		}
	}
	chats, err := GetOnlySavedChats([]tg.InputPeerChannel{{ChannelID: 10}}, database)
	if err != nil || len(chats) != 1 || chats[0].AccessHash != 456 {
		t.Fatalf("chats: %v, %v", chats, err)
	}
}

func assertQueued(t *testing.T, database *sql.DB) {
	t.Helper()
	var queued int
	if err := database.QueryRow(`select count(*) from rating_queue where chatId=10 and messageId=1`).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("queued: %d, %v", queued, err)
	}
}

func TestChannelSenderReplay(t *testing.T) {
	database := reactionDatabase(t)
	msg := &tg.Message{ID: 1, Message: "first"}
	saved, err := SaveMessage(msg, 10, database)
	if err != nil || saved.UserID != -10 {
		t.Fatalf("post: %+v, %v", saved, err)
	}
	assertQueued(t, database)

	if _, err := database.Exec(`update messages set userId=0, forwarded=1; delete from rating_queue`); err != nil {
		t.Fatal(err)
	}
	msg.FromID = &tg.PeerChannel{ChannelID: 7}
	msg.Message = "replay"
	if _, err := SaveMessage(msg, 10, database); err != nil {
		t.Fatal(err)
	}
	saved, err = GetMessage(database, 10, 1)
	if err != nil || saved.UserID != -7 || !saved.Forwarded || saved.Body != "first" {
		t.Fatalf("repaired: %+v, %v", saved, err)
	}
	assertQueued(t, database)
}

func TestSyncPeerReactionsAtomicReplacement(t *testing.T) {
	database := reactionDatabase(t)

	r := Reaction{ChatID: 1, MessageID: 2, UserID: 3, SentDate: time.Unix(42, 0).UTC(), Emoticon: "👍"}
	if err := SaveReaction(database, r); err != nil {
		t.Fatal(err)
	}
	old := []Reaction{r}
	r.Emoticon = "🔥"
	custom := r
	custom.DocumentID = 123
	next := []Reaction{r, custom}

	assertStored := func(want []Reaction) {
		t.Helper()
		got, err := GetSavedReactions(database, 1, 2)
		if err != nil {
			t.Fatal(err)
		}
		slices.SortFunc(got, func(a, b Reaction) int { return cmp.Compare(a.DocumentID, b.DocumentID) })
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}

	if _, err := database.Exec(`create trigger fail_custom before insert on reactions
		when new.documentId=123 begin select raise(abort,'fail'); end`); err != nil {
		t.Fatal(err)
	}
	if err := SyncPeerReactions(database, old, next); err == nil {
		t.Fatal("expected failed insert")
	}
	assertStored(old)

	if _, err := database.Exec(`drop trigger fail_custom`); err != nil {
		t.Fatal(err)
	}
	if err := SyncPeerReactions(database, old, next); err != nil {
		t.Fatal(err)
	}
	assertStored(next)

	if err := SyncPeerReactions(database, next, nil); err != nil {
		t.Fatal(err)
	}
	assertStored(nil)
}
