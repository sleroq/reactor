package monitor

import (
	"context"
	"slices"
	"time"

	"github.com/go-faster/errors"
	"github.com/sleroq/reactor/src/db"
)

func (m Monitor) backfillThresholdTimes(ctx context.Context) error {
	const key = "threshold-reached:v1"
	var done bool
	if err := m.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM backfill_meta WHERE key=?)`, key).Scan(&done); err != nil || done {
		return err
	}
	decisions, err := db.UntimedForwards(ctx, m.db)
	if err != nil {
		return err
	}
	shared, err := m.loadSharedScores()
	if err != nil {
		return err
	}
	for _, d := range decisions {
		if err := ctx.Err(); err != nil {
			return err
		}
		at, err := m.replayForward(d, shared)
		if err != nil {
			return errors.Errorf("replaying forward %d/%d: %w", d.ChatID, d.MessageID, err)
		}
		if at == 0 {
			continue
		}
		if err := db.SaveThresholdTime(ctx, m.db, d, at); err != nil {
			return err
		}
	}
	_, err = m.db.ExecContext(ctx, `INSERT INTO backfill_meta VALUES(?,'done')`, key)
	return err
}

func (m Monitor) replayForward(d db.ForwardDecision, shared scoreContext) (int64, error) {
	msg, err := db.GetMessage(m.db, d.ChatID, d.MessageID)
	if err != nil {
		return 0, err
	}
	reactions, err := db.GetSavedReactions(m.db, d.ChatID, d.MessageID)
	if err != nil {
		return 0, err
	}
	replies, err := db.GetReplies(m.db, d.ChatID, d.MessageID)
	if err != nil {
		return 0, err
	}
	scores, err := m.parentScores(shared, d.ChatID, d.MessageID, nil)
	if err != nil {
		return 0, err
	}
	reactions = slices.DeleteFunc(reactions, func(r db.Reaction) bool { return r.SentDate.Unix() > d.Cutoff })
	replies = slices.DeleteFunc(replies, func(r db.Message) bool { return r.SentDate.Unix() > d.Cutoff })
	// Removed reactions or changed weights can make the original decision impossible to reproduce.
	if rateMessageBreakdown(reactions, replies, msg, time.Time{}, scores).Score != d.Score {
		return 0, nil
	}
	return thresholdReachedAt(msg, reactions, replies, scores, d.Threshold), nil
}
