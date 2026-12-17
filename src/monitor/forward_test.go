package monitor

import (
	"slices"
	"testing"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

type forwardingClient struct {
	telegramClient
	send func(int64, []db.Message, []int64, bool) error
}

func (c forwardingClient) ForwardMessages(_ db.Chat, peer tg.InputPeerClass, messages []db.Message, ids []int64, noQuote bool) error {
	return c.send(peer.(*tg.InputPeerChannel).ChannelID, messages, ids, noQuote)
}

func TestAlbumDeliveryRestart(t *testing.T) {
	t.Chdir(t.TempDir())
	database, err := db.SetupDB()
	if err != nil {
		t.Fatal(err)
	}
	chat := db.Chat{ID: 1}
	for _, source := range []int64{1, 2} {
		for _, id := range []int{9, 7} {
			_, err := db.SaveMessage(&tg.Message{ID: id, GroupedID: 77, FromID: &tg.PeerUser{UserID: 42}}, source, database)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	msg, err := db.GetMessage(database, 1, 9)
	if err != nil {
		t.Fatal(err)
	}

	calls := map[int64][][]int64{}
	client := forwardingClient{send: func(dest int64, messages []db.Message, ids []int64, noQuote bool) error {
		if noQuote || len(messages) != 2 || messages[0].ID != 7 || messages[1].ID != 9 || len(ids) != 2 || ids[0] == ids[1] {
			t.Fatalf("unexpected album: %+v, ids %v, noQuote %v", messages, ids, noQuote)
		}
		calls[dest] = append(calls[dest], ids)
		if dest == 10 && len(calls[dest]) == 1 {
			return errors.New("timeout")
		}
		return nil
	}}
	m := Monitor{db: database, bot: client, options: Options{NoQuoteWhitelist: []int64{42}, Chats: Chats{Destinations: []tg.InputPeerClass{
		&tg.InputPeerChannel{ChannelID: 10}, &tg.InputPeerChannel{ChannelID: 20},
	}}}}
	if err := m.forward(chat, msg); err == nil {
		t.Fatal("expected partial failure")
	}
	if len(calls[10]) != 1 || len(calls[20]) != 1 || slices.Equal(calls[10][0], calls[20][0]) {
		t.Fatalf("initial calls: %v", calls)
	}

	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	m.db, err = db.SetupDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.db.Close() }()
	m.options.NoQuoteWhitelist = nil
	slices.Reverse(m.options.Chats.Destinations)
	if err := m.resumeDeliveries(chat); err != nil {
		t.Fatal(err)
	}
	if err := m.forward(chat, msg); err != nil {
		t.Fatal(err)
	}
	if len(calls[10]) != 2 || len(calls[20]) != 1 || !slices.Equal(calls[10][0], calls[10][1]) {
		t.Fatalf("retry calls: %v", calls)
	}

	for _, id := range []int{7, 9} {
		for _, source := range []int64{1, 2} {
			saved, err := db.GetMessage(m.db, source, id)
			if err != nil || saved.Forwarded != (source == 1) {
				t.Fatalf("saved %+v, err %v", saved, err)
			}
		}
	}
}

func TestLegacyForwardedAlbum(t *testing.T) {
	t.Chdir(t.TempDir())
	database, err := db.SetupDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	for _, id := range []int{1, 2} {
		_, err := db.SaveMessage(&tg.Message{ID: id, GroupedID: 99, FromID: &tg.PeerUser{UserID: 42}}, 10, database)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := db.UpdateForwarded(database, 10, 1); err != nil {
		t.Fatal(err)
	}
	m := Monitor{db: database, options: Options{Chats: Chats{Destinations: []tg.InputPeerClass{&tg.InputPeerSelf{}}}}}
	if err := m.forward(db.Chat{ID: 10}, db.Message{ID: 2, ChatID: 10, GroupedID: 99}); err != nil {
		t.Fatal(err)
	}
	saved, err := db.GetMessage(database, 10, 2)
	if err != nil || !saved.Forwarded {
		t.Fatalf("saved %+v, err %v", saved, err)
	}
}

func TestDeliveryCommitFailureReusesRandomID(t *testing.T) {
	t.Chdir(t.TempDir())
	database, err := db.SetupDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	chat := db.Chat{ID: 10}
	msg, err := db.SaveMessage(&tg.Message{ID: 1, FromID: &tg.PeerUser{UserID: 42}}, chat.ID, database)
	if err != nil {
		t.Fatal(err)
	}
	_, err = database.Exec(`create trigger fail_commit before update of forwarded on messages
 begin select raise(abort,'interrupted'); end`)
	if err != nil {
		t.Fatal(err)
	}
	var attempts []int64
	client := forwardingClient{send: func(_ int64, messages []db.Message, ids []int64, noQuote bool) error {
		if len(ids) != 1 || len(messages) != 1 || messages[0].ID != msg.ID || !noQuote {
			t.Fatalf("unexpected request: %v %v %v", messages, ids, noQuote)
		}
		attempts = append(attempts, ids[0])
		return nil
	}}
	m := Monitor{db: database, bot: client}
	m.options.Chats.Destinations = []tg.InputPeerClass{&tg.InputPeerChannel{ChannelID: 20}}
	if err := m.forward(chat, msg); err == nil {
		t.Fatal("expected commit error")
	}
	if _, err := database.Exec(`drop trigger fail_commit`); err != nil {
		t.Fatal(err)
	}
	if err := m.forward(chat, msg); err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2 || attempts[0] != attempts[1] {
		t.Fatalf("random IDs: %v", attempts)
	}
}
