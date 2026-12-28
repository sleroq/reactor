package monitor

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

// RerateUser refreshes historical votes after an ignore-list change.
func (m Monitor) RerateUser(userID int64) error {
	parents, err := db.AffectedParentsForUser(m.db, userID)
	if err != nil {
		return err
	}
	for chatID, ids := range parents {
		for batch := range slices.Chunk(ids, 200) {
			if err := m.RerateParents(chatID, batch); err != nil {
				return errors.Errorf("rerating chat %d: %w", chatID, err)
			}
		}
	}
	return nil
}

// RerateParents recomputes existing ratings from local data without triggering delivery.
func (m Monitor) RerateParents(chatID int64, parentIDs []int) error {
	canonical, err := db.RatedParentIDs(m.db, chatID, parentIDs)
	if err != nil || len(canonical) == 0 {
		return err
	}
	ids := slices.Collect(maps.Keys(canonical))
	messages, err := db.GetMessagesByIDs(m.db, chatID, ids)
	if err != nil {
		return err
	}
	inputs, err := m.ratingInputsForParents(chatID, ids)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	best := make(map[int]db.Rating)
	for _, msg := range messages {
		id := canonical[msg.ID]
		b := inputs.breakdown(msg, time.Time{})
		if prev, ok := best[id]; !ok || prev.Score < b.Score {
			best[id] = db.Rating{RatingBreakdown: b, ChatID: chatID, MessageID: id,
				GroupedID: msg.GroupedID, Category: categoryOf(msg).String(), EvaluatedAt: now}
		}
	}
	return db.SaveLegacyBatch(m.db, slices.Collect(maps.Values(best)), nil, "", 0)
}

func (m Monitor) ratingInputsForParents(chatID int64, ids []int) (ratingInputs, error) {
	scores, err := m.loadSharedScores()
	if err != nil {
		return ratingInputs{}, err
	}
	reactions, err := db.GetReactionsForParents(m.db, chatID, ids)
	if err != nil {
		return ratingInputs{}, err
	}
	replies, err := db.GetRepliesForParents(m.db, chatID, ids)
	if err != nil {
		return ratingInputs{}, err
	}
	scores.replyScores, err = db.GetReplyEntriesForParents(m.db, chatID, ids)
	if err != nil {
		return ratingInputs{}, err
	}
	contexts, err := db.GetReactionContextScoresForParents(m.db, chatID, ids)
	if err != nil {
		return ratingInputs{}, err
	}
	return indexInputs(reactions, replies, scores, contexts), nil
}

func (m Monitor) backfillLocal(ctx context.Context, now time.Time) error {
	chats, err := db.LegacyChats(ctx, m.db)
	if err != nil {
		return err
	}
	for _, chat := range m.options.Chats.Sources {
		chats[chat.ChannelID] = true
	}

	for chat, ratings := range chats {
		key := fmt.Sprintf("stats:v4:%d:%t", chat, ratings)
		var done bool
		if err := m.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM backfill_meta WHERE key=?)`, key).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		if err := m.backfillChat(ctx, chat, ratings, now); err != nil {
			return errors.Errorf("backfill chat %d: %w", chat, err)
		}
		if _, err := m.db.ExecContext(ctx, `INSERT INTO backfill_meta VALUES(?,'done')`, key); err != nil {
			return err
		}
	}
	return m.backfillThresholdTimes(ctx)
}

func (m Monitor) backfillChat(ctx context.Context, chat int64, watched bool, now time.Time) error {
	var destination string
	var channelID int64
	if len(m.options.Chats.Destinations) > 0 {
		primary := m.options.Chats.Destinations[0]
		destination = destinationKey(primary)
		if channel, ok := primary.(*tg.InputPeerChannel); ok {
			channelID = channel.ChannelID
		}
	}

	required, err := db.LegacyRatingIDs(m.db, chat, watched)
	if err != nil {
		return err
	}
	scores, err := m.loadSharedScores()
	if err != nil {
		return err
	}
	backfill := legacyStats{
		watched:  watched,
		required: required,
		now:      now.Unix(),
		albums:   make(map[int64]int),
		best:     make(map[int64]int),
	}

	after := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		messages, inputs, err := m.legacyInputs(chat, after, scores)
		if err != nil {
			return err
		}
		if len(messages) == 0 {
			break
		}
		ratings, forwards := backfill.evaluateBatch(messages, inputs, m.options.ThresholdMaturityAge)
		if err := db.SaveLegacyBatch(m.db, ratings, forwards, destination, channelID); err != nil {
			return err
		}
		after = messages[len(messages)-1].ID
	}
	return m.estimateThresholds(ctx, chat, backfill.samples, now)
}

func (m Monitor) legacyInputs(chat int64, after int, scores scoreContext) ([]db.Message, ratingInputs, error) {
	messages, reactions, replies, err := db.LegacyBatch(m.db, chat, after)
	if err != nil || len(messages) == 0 {
		return nil, ratingInputs{}, err
	}
	last := messages[len(messages)-1].ID
	scores.replyScores, err = db.GetReplyEntriesForRange(m.db, chat, after, last)
	if err != nil {
		return nil, ratingInputs{}, err
	}
	contexts, err := db.GetReactionContextScoresForRange(m.db, chat, after, last)
	if err != nil {
		return nil, ratingInputs{}, err
	}
	return messages, indexInputs(reactions, replies, scores, contexts), nil
}

type legacyStats struct {
	watched  bool
	required map[int]bool
	albums   map[int64]int
	best     map[int64]int
	now      int64
	samples  []matureSample
}

func (s *legacyStats) evaluateBatch(messages []db.Message, inputs ratingInputs, maturity time.Duration) ([]db.Rating, []db.Rating) {
	var ratings, forwards []db.Rating
	for _, msg := range messages {
		id := msg.ID
		if msg.GroupedID != 0 {
			// Batches are ordered by ID, including across album boundaries.
			if s.albums[msg.GroupedID] == 0 {
				s.albums[msg.GroupedID] = id
			}
			id = s.albums[msg.GroupedID]
		}
		if s.watched {
			s.samples = append(s.samples, inputs.mature(msg, maturity))
		}

		if !s.shouldRate(msg, id, inputs) {
			continue
		}
		b := inputs.breakdown(msg, time.Time{})
		row := db.Rating{RatingBreakdown: b, ChatID: msg.ChatID, MessageID: id, GroupedID: msg.GroupedID,
			Category: categoryOf(msg).String(), EvaluatedAt: s.now}
		if msg.Forwarded {
			forwards = append(forwards, row)
		}
		if (s.watched || s.required[id]) && s.recordBest(msg.GroupedID, b.Score) {
			ratings = append(ratings, row)
		}
	}
	return ratings, forwards
}

func (s *legacyStats) shouldRate(msg db.Message, id int, inputs ratingInputs) bool {
	if msg.Forwarded || s.required[id] || s.required[msg.ID] {
		return true
	}
	if !s.watched {
		return false
	}
	return len(inputs.reactions[msg.ID]) > 0 ||
		len(inputs.replies[msg.ID]) > 0 || stopWordPattern.MatchString(msg.Body)
}

// Compare members within this run, not against a stale pre-migration score.
func (s *legacyStats) recordBest(groupID int64, score int) bool {
	if groupID == 0 {
		return true
	}
	if best, ok := s.best[groupID]; ok && best >= score {
		return false
	}
	s.best[groupID] = score
	return true
}

// A message's score at maturity is fixed, so compute it once rather than
// loading and scoring the same history window for every day it belongs to.
func (m Monitor) estimateThresholds(ctx context.Context, chat int64, samples []matureSample, now time.Time) error {
	if len(samples) == 0 {
		return nil
	}

	slices.SortFunc(samples, func(a, b matureSample) int { return cmp.Compare(a.sentAt, b.sentAt) })
	const day = 24 * time.Hour
	start := time.Unix(samples[0].sentAt, 0).UTC().Add(m.options.ThresholdHistoryWindow)
	at := start.Truncate(day).Add(12 * time.Hour)
	if at.Before(start) {
		at = at.Add(day)
	}

	lo, hi := 0, 0
	for ; !at.After(now); at = at.Add(day) {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := at.Add(-m.options.ThresholdMaturityAge)
		begin := end.Add(-m.options.ThresholdHistoryWindow).Unix()
		for lo < len(samples) && samples[lo].sentAt < begin {
			lo++
		}
		for hi < len(samples) && samples[hi].sentAt <= end.Unix() {
			hi++
		}
		values := m.calculateThresholds(samples[lo:hi])
		if err := db.SaveThresholds(m.db, chat, at, values.sample(hi-lo), true); err != nil {
			return err
		}
	}
	return nil
}
