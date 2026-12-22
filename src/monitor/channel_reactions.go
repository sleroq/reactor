package monitor

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

func (m Monitor) channelLoop(ctx context.Context, api *tg.Client, limited *atomic.Bool) error {
	var channels []db.Chat
	for _, peer := range m.options.Chats.Destinations {
		if ch, ok := peer.(*tg.InputPeerChannel); ok {
			channels = append(channels, db.Chat{ID: ch.ChannelID, AccessHash: ch.AccessHash})
		}
	}

	nextHead := make(map[int64]time.Time)
	nextInfo := make(map[int64]time.Time)
	for {
		for _, ch := range channels {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if limited.Load() {
				break
			}
			m.channelPass(ctx, api, ch, nextInfo, nextHead, limited)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(passDelay):
		}
	}
}

func (m Monitor) channelPass(ctx context.Context, api *tg.Client, ch db.Chat, nextInfo, nextHead map[int64]time.Time, limited *atomic.Bool) {
	now := time.Now()
	if !now.Before(nextInfo[ch.ID]) {
		nextInfo[ch.ID] = now.Add(time.Hour)
		if err := m.channelInfo(ctx, api, ch); err != nil {
			m.logger.Warnw("destination metadata unavailable", "channel", ch.ID, "error", err)
		}
	}
	// Run one history page and one refresh batch per pass. Failures on
	// an inaccessible destination must not stop the source monitor.
	head := !now.Before(nextHead[ch.ID])
	if err := m.channelHistory(ctx, ch, head, limited); err != nil {
		m.logger.Warnw("destination history", "channel", ch.ID, "error", err)
	} else if head {
		nextHead[ch.ID] = now.Add(2 * time.Minute)
	}

	if limited.Load() {
		return
	}
	if err := m.refreshChannel(ctx, ch, now); err != nil {
		m.logger.Warnw("destination refresh", "channel", ch.ID, "error", err)
	}
}

func (m Monitor) channelInfo(ctx context.Context, api *tg.Client, ch db.Chat) error {
	peer := &tg.InputChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash}
	result, err := api.ChannelsGetChannels(ctx, []tg.InputChannelClass{peer})
	if err != nil {
		return err
	}
	for _, entry := range result.GetChats() {
		if channel, ok := entry.(*tg.Channel); ok && channel.ID == ch.ID {
			return db.SaveChat(channel, m.db)
		}
	}
	return errors.New("destination not found")
}

func (m Monitor) channelHistory(ctx context.Context, ch db.Chat, head bool, limited *atomic.Bool) error {
	state, err := db.ReadChannelState(m.db, ch.ID)
	if err != nil {
		return err
	}
	if head && (state.Newest != 0 || state.Done) {
		if err := m.channelHead(ctx, ch, &state, limited); err != nil {
			return err
		}
	}
	if state.Done {
		return nil
	}
	entries, err := m.channelPage(ctx, ch, db.HistoryPage{Before: state.Oldest}, limited)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		state.Done = true
	} else {
		state.Oldest = entries[len(entries)-1].GetID()
		state.Newest = max(state.Newest, entries[0].GetID())
	}
	return m.storePosts(ch, entries, time.Now(), &state)
}

func (m Monitor) channelHead(ctx context.Context, ch db.Chat, state *db.ChannelState, limited *atomic.Bool) error {
	// Don't advance the high water mark until the whole gap is closed.
	page := db.HistoryPage{After: state.Newest}
	for {
		entries, err := m.channelPage(ctx, ch, page, limited)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			break
		}
		state.Newest = max(state.Newest, entries[0].GetID())
		page.Before = entries[len(entries)-1].GetID()
		if err := m.storePosts(ch, entries, time.Now(), nil); err != nil {
			return err
		}
		if page.Before == page.After+1 {
			break
		}
	}
	if state.Newest == page.After {
		return nil
	}
	return db.SaveChannelPage(m.db, ch.ID, nil, nil, m.options.WideRange, state)
}

// Read through a trailing album before checkpointing. The next offset is
// exclusive, so unrelated entries in the lookahead page aren't lost.
func (m Monitor) channelPage(ctx context.Context, ch db.Chat, page db.HistoryPage, limited *atomic.Bool) ([]tg.MessageClass, error) {
	var entries []tg.MessageClass
	var trailing int64
	for {
		if limited.Load() {
			return nil, errDeferred
		}
		part, err := m.bot.GetHistory(ctx, ch, page)
		if err != nil {
			return nil, err
		}
		if len(part) == 0 {
			return entries, nil
		}
		for _, item := range part {
			id := item.GetID()
			if !historyIDInRange(id, page.After, page.Before) {
				return nil, errors.Errorf("out of order destination history id %d", id)
			}
			if trailing != 0 && albumID(item) != trailing {
				return entries, nil
			}
			entries = append(entries, item)
			page.Before = id
		}
		trailing = albumID(part[len(part)-1])
		if trailing == 0 {
			return entries, nil
		}
	}
}

func albumID(entry tg.MessageClass) int64 {
	if msg, ok := entry.(*tg.Message); ok {
		return msg.GroupedID
	}
	return 0
}

func (m Monitor) refreshChannel(ctx context.Context, ch db.Chat, now time.Time) error {
	batch, err := db.DueChannelMessages(m.db, ch.ID, now)
	if err != nil || len(batch.IDs) == 0 {
		return err
	}
	entries, err := m.bot.GetMessages(ctx, ch.ID, ch.AccessHash, batch.IDs)
	if err != nil {
		return err
	}

	// If the canonical post disappeared, retire it. Do not accidentally
	// create a second post for a surviving album member.
	present := make(map[int]bool)
	for _, entry := range entries {
		if msg, ok := entry.(*tg.Message); ok {
			present[msg.ID] = true
		}
	}
	entries = slices.DeleteFunc(entries, func(entry tg.MessageClass) bool {
		parent := batch.Parent[entry.GetID()]
		return parent != 0 && !present[parent]
	})
	return m.storePosts(ch, entries, now, nil)
}

func (m Monitor) storePosts(ch db.Chat, entries []tg.MessageClass, now time.Time, state *db.ChannelState) error {
	albums := make(map[int64]int)
	var posts []db.ChannelPost
	var deleted []int
	for _, entry := range entries {
		switch msg := entry.(type) {
		case *tg.MessageEmpty:
			deleted = append(deleted, msg.ID)
		case *tg.Message:
			if peer, ok := msg.PeerID.(*tg.PeerChannel); !ok || peer.ChannelID != ch.ID {
				return errors.Errorf("unexpected peer for destination message %d", msg.ID)
			}
			i, known := albums[msg.GroupedID]
			if !known {
				i = len(posts)
				post := db.ChannelPost{ID: msg.ID, Group: msg.GroupedID, Reactions: make(map[string]int), UpdatedAt: now.Unix()}
				posts = append(posts, post)
				if msg.GroupedID != 0 {
					albums[msg.GroupedID] = i
				}
			}
			m.addChannelItem(&posts[i], msg)
		}
	}
	for i, p := range posts {
		posts[i].NextCheck = now.Add(refreshAfter(now.Sub(time.Unix(p.PostedAt, 0)))).Unix()
	}
	return db.SaveChannelPage(m.db, ch.ID, posts, deleted, m.options.WideRange, state)
}

func (m Monitor) addChannelItem(p *db.ChannelPost, msg *tg.Message) {
	p.Members = append(p.Members, msg.ID)
	if msg.ID <= p.ID {
		p.ID = msg.ID
		p.PostedAt = int64(msg.Date)
		switch msg.Media.(type) {
		case *tg.MessageMediaPhoto, *tg.MessageMediaStory:
			p.WithPhoto = true
		default:
			p.WithPhoto = false
		}
	}

	if body := strings.TrimSpace(msg.Message); body != "" {
		p.Body = body
	}
	if from, ok := msg.FwdFrom.FromID.(*tg.PeerChannel); ok && msg.FwdFrom.ChannelPost > 0 {
		for _, source := range m.options.Chats.Sources {
			if source.ChannelID == from.ChannelID {
				p.HeaderChat = from.ChannelID
				p.HeaderMessage = msg.FwdFrom.ChannelPost
				break
			}
		}
	}

	p.Views = max(p.Views, msg.Views)
	p.Forwards = max(p.Forwards, msg.Forwards)
	addCounts(p.Reactions, msg.Reactions.Results)
}

func addCounts(counts map[string]int, results []tg.ReactionCount) {
	for _, result := range results {
		var key string
		switch r := result.Reaction.(type) {
		case *tg.ReactionEmoji:
			key = r.Emoticon
		case *tg.ReactionCustomEmoji:
			key = "custom:" + strconv.FormatInt(r.DocumentID, 10)
		case *tg.ReactionPaid:
			key = "paid"
		default:
			continue
		}
		counts[key] += result.Count
	}
}

func refreshAfter(age time.Duration) time.Duration {
	const day = 24 * time.Hour
	switch {
	case age < 6*time.Hour:
		return 15 * time.Minute
	case age < 2*day:
		return 2 * time.Hour
	case age < 14*day:
		return 12 * time.Hour
	case age < 90*day:
		return 3 * day
	default:
		return 14 * day
	}
}
