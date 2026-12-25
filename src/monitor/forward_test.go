package monitor

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

type forwardingClient struct {
	telegramClient
	send func(int64, []db.Message, []int64, bool) ([]int, error)
}

func (c forwardingClient) ForwardMessages(_ context.Context, _ db.Chat, peer tg.InputPeerClass, messages []db.Message, ids []int64, noQuote bool) ([]int, error) {
	return c.send(peer.(*tg.InputPeerChannel).ChannelID, messages, ids, noQuote)
}

func forwardRating() db.Rating {
	threshold := 35
	return db.Rating{
		Score: 44, Category: "text", Threshold: &threshold,
		EvaluatedAt: 99, Support: db.Support{ScoutIDs: []int64{7, 8}},
	}
}

func TestAlbumDeliveryRestart(t *testing.T) {
	t.Chdir(t.TempDir())
	database, err := db.SetupDB()
	requireNoError(t, err)
	chat := db.Chat{ID: 1}
	msg := saveTestAlbum(t, database)

	calls := map[int64][][]int64{}
	client := albumTimeoutClient(t, calls)
	requireNoError(t, db.SetChannelQuoted(database, db.QuoteChannel{ID: 81}, true))
	m := Monitor{db: database, bot: client, options: Options{Chats: Chats{Destinations: []tg.InputPeerClass{
		&tg.InputPeerChannel{ChannelID: 10}, &tg.InputPeerChannel{ChannelID: 20},
	}}}}
	if err := m.forward(t.Context(), chat, msg, forwardRating()); err == nil {
		t.Fatal("expected partial failure")
	}
	if len(calls[10]) != 1 || len(calls[20]) != 1 || slices.Equal(calls[10][0], calls[20][0]) {
		t.Fatalf("initial calls: %v", calls)
	}

	requireNoError(t, database.Close())
	m.db, err = db.SetupDB()
	requireNoError(t, err)
	defer func() { _ = m.db.Close() }()
	channels, err := db.QuotedChannels(m.db)
	requireNoError(t, err)
	if !slices.Equal(channels, []db.QuoteChannel{{ID: 81}}) {
		t.Fatalf("quote list after restart: %v", channels)
	}
	requireNoError(t, db.SetChannelQuoted(m.db, db.QuoteChannel{ID: 81}, false))
	slices.Reverse(m.options.Chats.Destinations)
	requireNoError(t, m.resumeDeliveries(t.Context(), chat))
	requireNoError(t, m.forward(t.Context(), chat, msg, forwardRating()))
	if len(calls[10]) != 2 || len(calls[20]) != 1 || !slices.Equal(calls[10][0], calls[10][1]) {
		t.Fatalf("retry calls: %v", calls)
	}

	checkAlbumForwards(t, &m)
	checkAlbumSupport(t, &m)
}

func saveTestAlbum(t *testing.T, database *sql.DB) db.Message {
	t.Helper()
	for _, source := range []int64{1, 2} {
		for _, id := range []int{9, 7} {
			_, err := db.SaveMessage(&tg.Message{
				ID: id, GroupedID: 77, FromID: &tg.PeerUser{UserID: 42},
				FwdFrom: tg.MessageFwdHeader{FromID: &tg.PeerChannel{ChannelID: 81}},
			}, source, database)
			requireNoError(t, err)
		}
	}
	msg, err := db.GetMessage(database, 1, 9)
	requireNoError(t, err)
	return msg
}

func checkAlbumSupport(t *testing.T, m *Monitor) {
	t.Helper()
	var count int
	const query = `SELECT count(*) FROM post_support WHERE chatId=1 AND groupedId=77 AND singleId=0
 AND closerId IS NULL AND scoutIds='[7,8]' AND decidedAt=99`
	requireNoError(t, m.db.QueryRow(query).Scan(&count))
	if count != 1 {
		t.Fatalf("got %d decisions", count)
	}
}

func albumTimeoutClient(t *testing.T, calls map[int64][][]int64) forwardingClient {
	t.Helper()
	return forwardingClient{send: func(dest int64, messages []db.Message, ids []int64, noQuote bool) ([]int, error) {
		if noQuote || len(messages) != 2 || messages[0].ID != 7 || messages[1].ID != 9 || len(ids) != 2 || ids[0] == ids[1] {
			t.Fatalf("unexpected album: %+v, ids %v, noQuote %v", messages, ids, noQuote)
		}
		calls[dest] = append(calls[dest], ids)
		if dest == 10 && len(calls[dest]) == 1 {
			return nil, errors.New("timeout")
		}
		return []int{50, 51}, nil
	}}
}

func checkAlbumForwards(t *testing.T, m *Monitor) {
	t.Helper()
	var count int
	err := m.db.QueryRow(`select count(*) from forwards f join channel_posts p using(destChannelId,destMessageId)
		where f.chatId = 1 and f.messageId = 7 and f.groupedId = 77 and f.category = 'text'
		and f.score = 44 and f.threshold = 35 and f.noQuote = 0 and f.destMessageId = 50
		and f.destChannelId in (10,20) and f.destination = 'channel:' || f.destChannelId
		and p.matchMethod = 'live' and p.sourceChatId = 1 and p.sourceMessageId = 7
		and p.postedAt = f.forwardedAt and p.nextCheckAt = p.postedAt + 900`).Scan(&count)
	if err != nil || count != 2 {
		t.Fatalf("linked album forwards = %d, err %v", count, err)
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
	if err := m.forward(t.Context(), db.Chat{ID: 10}, db.Message{ID: 2, ChatID: 10, GroupedID: 99}, forwardRating()); err != nil {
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
	requireNoError(t, err)
	defer func() { _ = database.Close() }()
	chat := db.Chat{ID: 10}
	// User and channel IDs can overlap; only channel forwards retain attribution.
	requireNoError(t, db.SetChannelQuoted(database, db.QuoteChannel{ID: 42}, true))
	msg, err := db.SaveMessage(&tg.Message{ID: 1, FromID: &tg.PeerUser{UserID: 42}}, chat.ID, database)
	requireNoError(t, err)
	_, err = database.Exec(`create trigger fail_commit before update of forwarded on messages
		begin select raise(abort,'interrupted'); end`)
	requireNoError(t, err)
	var attempts []int64
	client := forwardingClient{send: func(_ int64, messages []db.Message, ids []int64, noQuote bool) ([]int, error) {
		if len(ids) != 1 || len(messages) != 1 || messages[0].ID != msg.ID || !noQuote {
			t.Fatalf("unexpected request: %v %v %v", messages, ids, noQuote)
		}
		attempts = append(attempts, ids[0])
		return nil, nil
	}}
	m := Monitor{db: database, bot: client}
	m.options.Chats.Destinations = []tg.InputPeerClass{&tg.InputPeerChannel{ChannelID: 20}}
	if err := m.forward(t.Context(), chat, msg, forwardRating()); err == nil {
		t.Fatal("expected commit error")
	}
	if _, err := database.Exec(`drop trigger fail_commit`); err != nil {
		t.Fatal(err)
	}
	requireNoError(t, m.forward(t.Context(), chat, msg, forwardRating()))
	if len(attempts) != 2 || attempts[0] != attempts[1] {
		t.Fatalf("random IDs: %v", attempts)
	}
}

func TestLegacyPendingDelivery(t *testing.T) {
	t.Chdir(t.TempDir())
	database, err := db.SetupDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	chat := db.Chat{ID: 1}
	if _, err := db.SaveMessage(&tg.Message{ID: 7, Media: &tg.MessageMediaPhoto{}}, chat.ID, database); err != nil {
		t.Fatal(err)
	}

	_, err = database.Exec(`alter table pending_deliveries drop column category;
		alter table pending_deliveries drop column score;
		alter table pending_deliveries drop column threshold;
		insert into pending_deliveries(chatId, groupedId, singleId, destination, messageId, randomId, noQuote)
		values (1, 0, 7, 'channel:10', 7, 123, 1)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetupDeliveries(database); err != nil {
		t.Fatal(err)
	}

	client := forwardingClient{send: func(_ int64, _ []db.Message, ids []int64, _ bool) ([]int, error) {
		if !slices.Equal(ids, []int64{123}) {
			t.Fatalf("random IDs = %v", ids)
		}
		return nil, nil
	}}
	m := Monitor{db: database, bot: client}
	m.options.Chats.Destinations = []tg.InputPeerClass{&tg.InputPeerChannel{ChannelID: 10}}
	if err := m.resumeDeliveries(t.Context(), chat); err != nil {
		t.Fatal(err)
	}

	var ok bool
	err = database.QueryRow(`select category = 'photo' and score is null and threshold is null
		and destChannelId = 10 and destMessageId = 0 and not exists(select 1 from channel_posts)
		from forwards where chatId = 1 and messageId = 7`).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("legacy forward persisted = %v, err %v", ok, err)
	}
}
