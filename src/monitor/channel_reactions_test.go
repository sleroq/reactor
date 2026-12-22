package monitor

import (
	"context"
	"math"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

type destinationClient struct {
	telegramClient
	pages     map[db.HistoryPage][]tg.MessageClass
	refresh   []tg.MessageClass
	requested []int
}

func (c *destinationClient) GetHistory(_ context.Context, _ db.Chat, page db.HistoryPage) ([]tg.MessageClass, error) {
	entries, ok := c.pages[page]
	if !ok {
		return nil, errors.Errorf("unexpected offset %+v", page)
	}
	return entries, nil
}

func (c *destinationClient) GetMessages(_ context.Context, _ int64, _ int64, ids []int) ([]tg.MessageClass, error) {
	c.requested = ids
	return c.refresh, nil
}

func TestChannelHistoryAndRefresh(t *testing.T) {
	t.Chdir(t.TempDir())
	now := time.Now().Truncate(time.Second)
	channel := db.Chat{ID: 20}
	posted := int(now.Add(-time.Hour).Unix())
	post := func(id int) *tg.Message {
		return &tg.Message{ID: id, Date: posted, PeerID: &tg.PeerChannel{ChannelID: 20}}
	}
	caption, other, body, media := post(5), post(6), post(7), post(4)
	media.Media = &tg.MessageMediaPhoto{}
	body.Message = "\ttext   "
	body.Views = 42
	caption.GroupedID = 123
	other.GroupedID = 123
	caption.FwdFrom = tg.MessageFwdHeader{FromID: &tg.PeerChannel{ChannelID: 10}, ChannelPost: 2}
	caption.Views = 500
	caption.Forwards = 11
	caption.Reactions.Results = []tg.ReactionCount{
		{Reaction: &tg.ReactionEmoji{Emoticon: "❤"}, Count: 12},
		{Reaction: &tg.ReactionCustomEmoji{DocumentID: 123}, Count: 3},
		{Reaction: &tg.ReactionPaid{}, Count: 1},
	}
	other.Reactions.Results = []tg.ReactionCount{{Reaction: &tg.ReactionEmoji{Emoticon: "❤"}, Count: 2}}

	client := &destinationClient{pages: map[db.HistoryPage][]tg.MessageClass{
		{}: {body, other}, {Before: 6}: {caption, media}, {Before: 5}: {media}, {Before: 4}: nil,
		{After: 7}: {post(11)}, {After: 7, Before: 11}: {post(8)},
	}}
	m := newWatcher(t, client)
	seedChannelForwards(t, m, posted, now)

	var limited atomic.Bool
	limited.Store(true)
	if err := m.channelHistory(t.Context(), channel, false, &limited); !errors.Is(err, errDeferred) {
		t.Fatal(err)
	}
	limited.Store(false)
	for i, want := range []db.ChannelState{{Oldest: 5, Newest: 7}, {Oldest: 4, Newest: 7}, {Oldest: 4, Newest: 7, Done: true}, {Oldest: 4, Newest: 11, Done: true}} {
		if err := m.channelHistory(t.Context(), channel, i == 3, &limited); err != nil {
			t.Fatal(err)
		}
		if got, err := db.ReadChannelState(m.db, 20); err != nil || got != want {
			t.Fatalf("state %+v, %v want %+v", got, err, want)
		}
	}
	checkChannelLinks(t, m, posted)
	checkChannelRefresh(t, m, client, channel, caption, other, now)
}

func seedChannelForwards(t *testing.T, m *Monitor, posted int, now time.Time) {
	t.Helper()
	for id := 1; id <= 5; id++ {
		msg := &tg.Message{ID: id, Date: posted - 3600 + id, Message: " text"}
		switch id {
		case 1, 2:
			msg.GroupedID = 10
			msg.Message = ""
		case 5:
			msg.Message = ""
			msg.Media = &tg.MessageMediaPhoto{}
		}
		if _, err := db.SaveMessage(msg, 10, m.db); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.db.Exec(`UPDATE messages SET forwarded=1`); err != nil {
		t.Fatal(err)
	}
	if err := m.backfillLocal(t.Context(), now); err != nil {
		t.Fatal(err)
	}
}

func checkChannelLinks(t *testing.T, m *Monitor, posted int) {
	t.Helper()
	for dest, want := range map[int]struct {
		source int
		method string
	}{5: {1, "fwd_header"}, 7: {4, "body_time"}, 4: {5, "media_time"}} {
		var id, at int
		var method string
		err := m.db.QueryRow(`SELECT sourceMessageId,matchMethod,forwardedAt FROM channel_posts JOIN forwards USING(destChannelId,destMessageId)
 WHERE destChannelId=20 AND destMessageId=? AND sourceChatId=10 AND messageId=sourceMessageId`, dest).Scan(&id, &method, &at)
		if err != nil || id != want.source || method != want.method || at != posted {
			t.Errorf("dest %d: source %d %s at %d, %v", dest, id, method, at, err)
		}
	}
	var count int
	if err := m.db.QueryRow(`SELECT count(*) FROM channel_posts`).Scan(&count); err != nil || count != 5 {
		t.Fatalf("got %d posts, %v", count, err)
	}
	var emojis string
	err := m.db.QueryRow(`SELECT reactionsJson FROM channel_posts WHERE destMessageId=5 AND groupedId=123
 AND views=500 AND forwardsCount=11 AND reactionsTotal=18`).Scan(&emojis)
	if err != nil || emojis != `{"custom:123":3,"paid":1,"❤":14}` {
		t.Fatalf("got %s, %v", emojis, err)
	}
}

func checkChannelRefresh(t *testing.T, m *Monitor, client *destinationClient, channel db.Chat, caption, other *tg.Message, now time.Time) {
	t.Helper()
	if _, err := m.db.Exec(`UPDATE channel_posts SET nextCheckAt=0 WHERE destMessageId IN (5,7)`); err != nil {
		t.Fatal(err)
	}
	other.Views = 800
	other.Reactions.Results[0].Count = 5
	client.refresh = []tg.MessageClass{caption, other, &tg.MessageEmpty{ID: 7}}
	if err := m.refreshChannel(t.Context(), channel, now); err != nil {
		t.Fatal(err)
	}
	slices.Sort(client.requested)
	if !slices.Equal(client.requested, []int{5, 6, 7}) {
		t.Fatalf("requested %v", client.requested)
	}
	var next int64
	err := m.db.QueryRow(`SELECT nextCheckAt FROM channel_posts WHERE destMessageId=5
 AND views=800 AND reactionsTotal=21 AND matchMethod='fwd_header' AND reactionsUpdatedAt=?`, now.Unix()).Scan(&next)
	if err != nil || next != now.Add(15*time.Minute).Unix() {
		t.Errorf("album refresh %d %v", next, err)
	}
	err = m.db.QueryRow(`SELECT nextCheckAt FROM channel_posts WHERE destMessageId=7 AND views=42`).Scan(&next)
	if err != nil || next != math.MaxInt64 {
		t.Errorf("deleted %d %v", next, err)
	}
}

func TestChannelRefreshInterval(t *testing.T) {
	const day = 24 * time.Hour
	for age, want := range map[time.Duration]time.Duration{0: 15 * time.Minute, 6 * time.Hour: 2 * time.Hour, 2 * day: 12 * time.Hour, 14 * day: 3 * day, 90 * day: 14 * day} {
		if got := refreshAfter(age); got != want {
			t.Errorf("age %v: got %v, want %v", age, got, want)
		}
	}
}
