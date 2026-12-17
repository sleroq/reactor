package monitor

import (
	"context"
	"database/sql"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/bot"
	"github.com/sleroq/reactor/src/db"
	"golang.org/x/sync/errgroup"
)

// Both workers share SQLite, but a slow history request never blocks live
// rating or delivery. Only the ratings worker sends posts.
func (m Monitor) Run(ctx context.Context, api *tg.Client, gaps <-chan struct{}, progress Progress) error {
	chats, err := db.GetOnlySavedChats(m.options.Chats.Sources, m.db)
	if err != nil {
		return err
	}
	if len(chats) != len(m.options.Chats.Sources) {
		return errors.New("not all monitored chats were resolved")
	}
	for _, chat := range chats {
		if err := db.InitHistory(m.db, chat.ID, time.Now().Add(-m.options.WideRange)); err != nil {
			return err
		}
	}

	workers, ctx := errgroup.WithContext(ctx)
	m.bot = bot.New(ctx, api)
	if m.options.Recover {
		workers.Go(func() error { return m.historyLoop(ctx, chats, gaps, progress.History) })
	}
	workers.Go(func() error { return m.ratingLoop(ctx, chats, progress.Rating) })
	return workers.Wait()
}

type Progress struct {
	History func(int64)
	Rating  func(int64, time.Duration)
}

const passDelay = 15 * time.Second

func (m Monitor) historyLoop(ctx context.Context, chats []db.Chat, gaps <-chan struct{}, progress func(int64)) error {
	var nextHead time.Time
	failures := make(map[int64]int)
	for {
		head := !time.Now().Before(nextHead)
		if head {
			nextHead = time.Now().Add(2 * time.Minute)
		}
		for _, chat := range chats {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var err error
			if head || failures[chat.ID] > 0 {
				err = m.reconcile(chat, false)
			}
			err = errors.Join(err, m.reconcile(chat, true))
			if fatal := m.checkFailure(chat.ID, "history", failures, err); fatal != nil {
				return fatal
			}
			if err == nil {
				progress(chat.ID)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-gaps:
			nextHead = time.Time{}
		case <-time.After(passDelay):
		}
	}
}

func (m Monitor) ratingLoop(ctx context.Context, chats []db.Chat, progress func(int64, time.Duration)) error {
	failures := make(map[int64]int)
	for {
		// Visit every source's recent queue before spending time on older work.
		recent := make(map[int64]error)
		for _, chat := range chats {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			recent[chat.ID] = errors.Join(m.resumeDeliveries(chat), m.rateDue(ctx, chat, true))
		}
		for _, chat := range chats {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			wide := m.rateDue(ctx, chat, false)
			lag, err := db.Lag(m.db, chat.ID)
			err = errors.Join(recent[chat.ID], wide, err)
			if fatal := m.checkFailure(chat.ID, "rating", failures, err); fatal != nil {
				return fatal
			}
			if err == nil {
				progress(chat.ID, lag)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(passDelay):
		}
	}
}

func (m Monitor) checkFailure(chat int64, worker string, failures map[int64]int, err error) error {
	if err == nil {
		failures[chat] = 0
		return nil
	}
	failures[chat]++
	if failures[chat] >= 4 {
		return errors.Wrapf(err, "%s failed for chat %d", worker, chat)
	}
	m.logger.Warnw("retrying monitor pass", "worker", worker, "chat", chat, "attempt", failures[chat], "error", err)
	return nil
}

func (m Monitor) reconcile(chat db.Chat, backfill bool) error {
	p, err := db.NextPage(m.db, chat.ID, backfill)
	if backfill && errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	history, err := m.bot.GetHistory(chat, p)
	if err != nil {
		return err
	}
	// Telegram returns accessible history newest first. Even a short page can
	// have a continuation; only an empty page or reaching the boundary ends it.
	var newest, oldest int
	for _, entry := range history {
		id := entry.GetID()
		if id <= p.After || (p.Before > 0 && id >= p.Before) || (oldest > 0 && id >= oldest) {
			return errors.Errorf("out of order history id %d in %+v", id, p)
		}
		if newest == 0 {
			newest = id
		}
		oldest = id
		switch msg := entry.(type) {
		case *tg.Message:
			peer, ok := msg.PeerID.(*tg.PeerChannel)
			if !ok || peer.ChannelID != chat.ID {
				return errors.Errorf("unexpected peer for history message %d", id)
			}
			if p.After == 0 && int64(msg.Date) < p.Since {
				oldest = 0
				return db.AdvancePage(m.db, chat.ID, p, newest, oldest)
			}
			if _, err := db.SaveMessage(msg, chat.ID, m.db); err != nil {
				return err
			}
		case *tg.MessageEmpty, *tg.MessageService:
		default:
			return errors.Errorf("unexpected history message %T", entry)
		}
	}
	return db.AdvancePage(m.db, chat.ID, p, newest, oldest)
}

func (m Monitor) reactionBatch(chat db.Chat, messages []db.Message) (map[int]tg.MessageReactions, map[int]bool, error) {
	updates, err := m.bot.GetMessagesReactions(chat, messages)
	if err != nil {
		return nil, nil, err
	}
	reactions := make(map[int]tg.MessageReactions, len(updates))
	for _, update := range updates {
		reactions[update.MsgID] = update.Reactions
	}
	// Telegram may omit messages with no reactions. Check them explicitly:
	// positive replies alone can exceed the threshold.
	var missing []int
	for _, msg := range messages {
		if _, ok := reactions[msg.ID]; !ok {
			missing = append(missing, msg.ID)
		}
	}
	gone := make(map[int]bool)
	if len(missing) > 0 {
		part, getErr := m.bot.GetMessages(chat.ID, chat.AccessHash, missing)
		if getErr != nil {
			err = getErr
		}
		for _, entry := range part {
			switch v := entry.(type) {
			case *tg.Message:
				reactions[v.ID] = v.Reactions
			case *tg.MessageEmpty, *tg.MessageService:
				gone[entry.GetID()] = true
			}
		}
	}

	return reactions, gone, err
}

func (m Monitor) rateDue(ctx context.Context, chat db.Chat, recent bool) error {
	now := time.Now()
	messages, err := db.DueRatings(m.db, chat.ID, now, now.Add(-m.options.NarrowRange), recent)
	if err != nil || len(messages) == 0 {
		return err
	}
	reactions, gone, err := m.reactionBatch(chat, messages)
	if reactions == nil {
		return err
	}

	for _, msg := range messages {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var next time.Time
		reaction, ok := reactions[msg.ID]
		if ok {
			checkErr := m.evaluate(chat, msg, reaction)
			if checkErr == nil {
				next = m.nextRating(msg, now, recent)
			} else if !errors.Is(checkErr, db.ErrMessageGone) {
				err = errors.Join(err, errors.Wrapf(checkErr, "evaluate %d", msg.ID))
				continue
			}
		} else if !gone[msg.ID] {
			err = errors.Join(err, errors.Errorf("missing reaction response for %d", msg.ID))
			continue
		}
		if finishErr := db.FinishRating(m.db, msg, next); finishErr != nil {
			return finishErr
		}
	}
	return err
}

func (m Monitor) nextRating(msg db.Message, now time.Time, recent bool) time.Time {
	limit := msg.SentDate.Add(m.options.WideRange)
	if !now.Before(limit) {
		return time.Time{}
	}
	delay := m.options.WideFrequency
	if recent {
		delay = m.options.NarrowFrequency
	}
	if now.Add(delay).After(limit) {
		return limit
	}
	return now.Add(delay)
}

func (m Monitor) evaluate(chat db.Chat, msg db.Message, update tg.MessageReactions) error {
	reactions, err := m.syncReactions(update, msg, chat.AccessHash)
	if err != nil || msg.Forwarded {
		return err
	}
	score, err := m.rateMessage(reactions, msg)
	if err != nil {
		return err
	}
	thresholds, err := m.dynamicThresholds(chat.ID, time.Now())
	if err != nil {
		return err
	}
	threshold := thresholds[categoryOf(msg)]
	if score <= threshold {
		return nil
	}
	msg, err = m.UpdateMessage(tg.InputChannel{ChannelID: chat.ID, AccessHash: chat.AccessHash}, msg)
	if err != nil {
		return err
	}
	score, err = m.rateMessage(reactions, msg)
	if err != nil || score <= threshold {
		return err
	}
	// An unrestricted historical replay can flood the destination with years
	// of old posts. Keep eligible late discoveries for review instead.
	held, err := db.HoldHistorical(m.db, msg, score)
	if err != nil {
		return err
	}
	if held {
		m.logger.Infow("historical post held for review", "chat", chat.ID, "message", msg.ID)
		return nil
	}
	return m.forward(chat, msg)
}
