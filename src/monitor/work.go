package monitor

import (
	"cmp"
	"context"
	"database/sql"
	"sync/atomic"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/bot"
	"github.com/sleroq/reactor/src/db"
	"golang.org/x/sync/errgroup"
)

// Workers share SQLite, but a slow history request never blocks live
// rating or delivery. Only the ratings worker sends posts.
func (m Monitor) Run(ctx context.Context, api *tg.Client, gaps <-chan struct{}, progress Progress) error {
	chats, err := db.GetOnlySavedChats(m.options.Chats.Sources, m.db)
	if err != nil {
		return err
	}
	if len(chats) != len(m.options.Chats.Sources) {
		return errors.New("not all monitored chats were resolved")
	}
	if err := m.initHistory(chats); err != nil {
		return err
	}
	if m.classifier != nil {
		m.classifierLiveSince, err = db.EnsureClassifierLiveSince(m.db, time.Now())
		if err != nil {
			return err
		}
	}
	if err := m.backfillLocal(ctx, time.Now()); err != nil {
		return errors.Errorf("backfilling local stats: %w", err)
	}

	workers, ctx := errgroup.WithContext(ctx)
	shared := tg.NewClient(newMonitorRPC(api.Invoker()))
	m.bot = bot.New(shared)
	var liveLimited atomic.Bool
	if m.options.Recover {
		workers.Go(func() error { return m.historyLoop(ctx, chats, gaps, progress.History, &liveLimited) })
	}
	workers.Go(func() error { return m.ratingLoop(ctx, chats, progress.Rating, &liveLimited) })
	workers.Go(func() error { return m.channelLoop(ctx, shared, &liveLimited) })
	if m.classifier != nil && m.options.ClassifierBackfill {
		ids := backfillChatIDs(chats)
		workers.Go(func() error { return m.classifyBackfillLoop(ctx, ids, &liveLimited, progress.Backfill) })
	}
	return workers.Wait()
}

func (m Monitor) initHistory(chats []db.Chat) error {
	for _, chat := range chats {
		if err := db.InitHistory(m.db, chat.ID, time.Now().Add(-m.options.WideRange)); err != nil {
			return err
		}
	}

	return nil
}

func (m Monitor) predatesClassifier(msg db.Message) bool {
	return m.classifier != nil && m.classifierLiveSince > 0 && msg.SentDate.Unix() < m.classifierLiveSince
}

type Progress struct {
	Backfill func(BackfillProgress)
	History  func(chat int64, limited bool)
	Rating   func(chat int64, stats db.WorkStats, limited bool)
}

const passDelay = 15 * time.Second

func (m Monitor) historyLoop(ctx context.Context, chats []db.Chat, gaps <-chan struct{}, progress func(int64, bool), liveLimited *atomic.Bool) error {
	var nextHead time.Time
	retryHead := make(map[int64]bool)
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
			if err := m.historyPass(ctx, chat, head, retryHead, failures, progress, liveLimited); err != nil {
				return err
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

func (m Monitor) historyPass(ctx context.Context, chat db.Chat, head bool, retryHead map[int64]bool, failures map[int64]int, progress func(int64, bool), liveLimited *atomic.Bool) error {
	var err error
	if head || retryHead[chat.ID] {
		err = m.reconcile(ctx, chat, false)
		retryHead[chat.ID] = err != nil
	}
	if err == nil && !liveLimited.Load() {
		err = m.reconcile(ctx, chat, true)
	}
	if fatal := m.checkFailure(chat.ID, "history", failures, err); fatal != nil {
		return fatal
	}
	if canReportProgress(err) {
		progress(chat.ID, err != nil)
	}
	return nil
}

func (m Monitor) ratingLoop(ctx context.Context, chats []db.Chat, progress func(int64, db.WorkStats, bool), liveLimited *atomic.Bool) error {
	failures := make(map[int64]int)
	for {
		// Visit every source's recent queue before spending time on older work.
		recent, limited, err := m.rateRecent(ctx, chats)
		if err != nil {
			return err
		}
		liveLimited.Store(limited)
		for _, chat := range chats {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var wide error
			if !limited {
				wide = m.rateDue(ctx, chat, false)
			}
			stats, err := db.ReadWorkStats(m.db, chat.ID, m.options.NarrowRange)
			err = errors.Join(recent[chat.ID], wide, err)
			if fatal := m.checkFailure(chat.ID, "rating", failures, err); fatal != nil {
				return fatal
			}
			if canReportProgress(err) {
				progress(chat.ID, stats, err != nil)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(passDelay):
		}
	}
}

func (m Monitor) rateRecent(ctx context.Context, chats []db.Chat) (map[int64]error, bool, error) {
	recent := make(map[int64]error)
	limited := false
	for _, chat := range chats {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		recent[chat.ID] = errors.Join(m.resumeDeliveries(ctx, chat), m.rateDue(ctx, chat, true))
		limited = limited || errors.Is(recent[chat.ID], errDeferred)
	}
	return recent, limited, nil
}

func canReportProgress(err error) bool { return err == nil || onlyDeferred(err) }

func (m Monitor) checkFailure(chat int64, worker string, failures map[int64]int, err error) error {
	if err == nil {
		failures[chat] = 0
		return nil
	}
	if onlyDeferred(err) {
		return nil
	}
	failures[chat]++
	if failures[chat] >= 4 {
		return errors.Errorf("%s failed for chat %d: %w", worker, chat, err)
	}
	m.logger.Warnw("retrying monitor pass", "worker", worker, "chat", chat, "attempt", failures[chat], "error", err)
	return nil
}

func (m Monitor) reconcile(ctx context.Context, chat db.Chat, backfill bool) error {
	p, err := db.NextPage(m.db, chat.ID, backfill)
	if backfill && errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	history, err := m.bot.GetHistory(ctx, chat, p)
	if err != nil {
		return err
	}

	// Telegram returns accessible history newest first. Even a short page can
	// have a continuation; only an empty page or reaching the boundary ends it.
	var newest, oldest int
	for _, entry := range history {
		id := entry.GetID()
		if !historyIDInRange(id, p.After, cmp.Or(oldest, p.Before)) {
			return errors.Errorf("out of order history id %d in %+v", id, p)
		}
		if newest == 0 {
			newest = id
		}
		oldest = id
		done, err := m.saveHistoryEntry(chat.ID, p, entry)
		if err != nil {
			return err
		}
		if done {
			oldest = 0
			break
		}
	}
	return db.AdvancePage(m.db, chat.ID, p, newest, oldest)
}

func historyIDInRange(id, after, before int) bool {
	return id > after && (before == 0 || id < before)
}

func (m Monitor) saveHistoryEntry(chatID int64, p db.HistoryPage, entry tg.MessageClass) (done bool, err error) {
	switch msg := entry.(type) {
	case *tg.Message:
		peer, ok := msg.PeerID.(*tg.PeerChannel)
		if !ok || peer.ChannelID != chatID {
			return false, errors.Errorf("unexpected peer for history message %d", msg.ID)
		}
		if p.After == 0 && int64(msg.Date) < p.Since {
			return true, nil
		}
		_, err = db.SaveMessage(msg, chatID, m.db)
		return false, err
	case *tg.MessageEmpty:
		return false, db.DeleteMessages(m.db, chatID, []int{msg.ID})
	case *tg.MessageService:
		return false, nil
	default:
		return false, errors.Errorf("unexpected history message %T", entry)
	}
}

func (m Monitor) reactionBatch(ctx context.Context, chat db.Chat, messages []db.Message) (map[int]tg.MessageReactions, map[int]bool, error) {
	updates, err := m.bot.GetMessagesReactions(ctx, chat, messages)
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
	if len(missing) == 0 {
		return reactions, nil, nil
	}
	return m.fetchMissingReactions(ctx, chat, missing, reactions)
}

func (m Monitor) fetchMissingReactions(ctx context.Context, chat db.Chat, missing []int, reactions map[int]tg.MessageReactions) (map[int]tg.MessageReactions, map[int]bool, error) {
	gone := make(map[int]bool)
	part, err := m.bot.GetMessages(ctx, chat.ID, chat.AccessHash, missing)
	var deleted []int
	for _, entry := range part {
		switch v := entry.(type) {
		case *tg.Message:
			reactions[v.ID] = v.Reactions
		case *tg.MessageEmpty:
			gone[v.ID] = true
			deleted = append(deleted, v.ID)
		case *tg.MessageService:
			gone[v.ID] = true
		}
	}
	if deleteErr := db.DeleteMessages(m.db, chat.ID, deleted); deleteErr != nil {
		return nil, nil, errors.Join(err, deleteErr)
	}
	// An incomplete response after a failed RPC is already accounted for.
	// Don't turn a flood wait into a second, non-retryable error.
	if err == nil {
		for _, id := range missing {
			if _, ok := reactions[id]; !ok && !gone[id] {
				return reactions, gone, errors.Errorf("missing reaction response for %d", id)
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
	return m.rateBatch(ctx, chat, messages, now, recent)
}

func (m Monitor) rateBatch(ctx context.Context, chat db.Chat, messages []db.Message, now time.Time, recent bool) error {
	reactions, gone, batchErr := m.reactionBatch(ctx, chat, messages)
	if reactions == nil {
		return batchErr
	}
	err := batchErr

	for _, msg := range messages {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var next time.Time
		reaction, ok := reactions[msg.ID]
		if ok {
			checkErr := m.evaluate(ctx, chat, msg, reaction)
			switch {
			case checkErr == nil:
				next = m.nextRating(msg, now, recent)
			case errors.Is(checkErr, db.ErrMessageGone):
				err = errors.Join(err, db.DeleteMessages(m.db, chat.ID, []int{msg.ID}))
				continue
			default:
				err = errors.Join(err, errors.Errorf("evaluate %d: %w", msg.ID, checkErr))
				continue
			}
		} else if !gone[msg.ID] {
			// Leave failed fallback lookups queued for retry.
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

func (m Monitor) evaluate(ctx context.Context, chat db.Chat, msg db.Message, update tg.MessageReactions) error {
	reactions, previous, err := m.syncReactions(ctx, update, msg, chat.AccessHash)
	if err != nil {
		return err
	}
	rating, err := m.rateMessage(ctx, reactions, msg)
	if err != nil {
		return err
	}
	now := time.Now()
	thresholds, err := m.dynamicThresholds(chat.ID, now)
	if err != nil {
		return err
	}

	category := categoryOf(msg)
	threshold := thresholds[category]
	if !msg.Forwarded && rating.Score > threshold {
		msg, err = m.UpdateMessage(ctx, tg.InputChannel{ChannelID: chat.ID, AccessHash: chat.AccessHash}, msg)
		if err != nil {
			return err
		}
		rating, err = m.rateMessage(ctx, reactions, msg)
		if err != nil {
			return err
		}
	}

	row := db.Rating{
		RatingBreakdown: rating.RatingBreakdown,
		Support:         rating.support(msg, threshold, previous, reactions),
		ChatID:          chat.ID,
		MessageID:       msg.ID,
		GroupedID:       msg.GroupedID,
		Category:        category.String(),
		Threshold:       &threshold,
		EvaluatedAt:     now.Unix(),
	}
	if !msg.Forwarded && rating.Score > threshold {
		row.Support.ThresholdReachedAt = rating.crossingTime(msg, reactions, threshold, now)
	}
	return m.applyRating(ctx, chat, msg, row)
}

func (m Monitor) applyRating(ctx context.Context, chat db.Chat, msg db.Message, rating db.Rating) error {
	if !msg.Forwarded && rating.Score > *rating.Threshold {
		held, err := m.holdForReview(msg, rating)
		if err != nil {
			return err
		}
		if !held {
			return m.forward(ctx, chat, msg, rating)
		}
	}
	if !msg.Forwarded && !msg.HasRating && rating.RatingBreakdown == (RatingBreakdown{}) {
		return nil
	}
	if err := db.SaveRating(m.db, rating); err != nil {
		return errors.Errorf("saving rating: %w", err)
	}
	return nil
}

// Historical candidates are scored but must not trigger a delivery.
func (m Monitor) holdForReview(msg db.Message, rating db.Rating) (bool, error) {
	held, err := db.HoldHistorical(m.db, msg, rating.Score)
	if err != nil {
		return false, err
	}
	if held {
		m.logger.Infow("historical post held for review", "chat", msg.ChatID, "message", msg.ID)
	} else if m.predatesClassifier(msg) {
		m.logger.Infow("skipping forward for pre-classifier message",
			"chat", msg.ChatID, "message", msg.ID, "score", rating.Score, "threshold", *rating.Threshold)
		return true, nil
	}
	return held, nil
}
