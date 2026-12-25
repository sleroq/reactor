package db

import (
	"database/sql"
	"encoding/json"
)

// Support is attached to one logical post, not to each delivery destination.
type Support struct {
	ScoutIDs           []int64
	CloserID           int64
	VotedAt            int64
	Points             int
	ThresholdReachedAt int64 // Unix seconds; zero if unknown.
}

// Scouts on misses supply the denominator. The first queue decision freezes
// attribution even if forwarding fails and resumes after restart.
func saveSupport(tx *sql.Tx, r Rating, publishing bool) error {
	s := r.Support
	var decidedAt *int64
	var decisionRepliesBonus *int
	if publishing {
		decidedAt = &r.EvaluatedAt
		decisionRepliesBonus = &r.RepliesBonus
	} else {
		s.ThresholdReachedAt = 0
	}
	if s.CloserID != 0 {
		ok, err := confirmsCrossing(tx, r)
		if err != nil {
			return err
		}
		if !publishing || !ok {
			s.CloserID = 0
		}
	}
	scouts, err := json.Marshal(s.ScoutIDs)
	if err != nil {
		return err
	}
	msg := Message{ChatID: r.ChatID, GroupedID: r.GroupedID, ID: r.MessageID}
	_, err = tx.Exec(`INSERT INTO post_support(chatId,groupedId,singleId,scoutIds,closerId,decidedAt,thresholdReachedAt,decisionRepliesBonus)
 VALUES(?,?,?,json(?),nullif(?,0),?,nullif(?,0),?)
 ON CONFLICT(chatId,groupedId,singleId) DO UPDATE SET
 scoutIds=excluded.scoutIds, closerId=excluded.closerId, decidedAt=excluded.decidedAt,
 thresholdReachedAt=excluded.thresholdReachedAt, decisionRepliesBonus=excluded.decisionRepliesBonus
 WHERE post_support.decidedAt IS NULL AND post_support.thresholdReachedAt IS NULL`,
		msg.ChatID, msg.GroupedID, singleID(msg), string(scouts), s.CloserID, decidedAt, s.ThresholdReachedAt, decisionRepliesBonus)
	return err
}

// Require a prior observation below or at the same threshold,
// with no other contribution explaining the crossing.
func confirmsCrossing(tx *sql.Tx, r Rating) (bool, error) {
	var ok bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM message_ratings
 WHERE chatId=? AND messageId=? AND evaluatedAt<? AND lastThreshold=? AND lastScore=?
 AND reactionsNeg=? AND repliesPos=? AND repliesNeg=? AND stopWordPenalty=?)`,
		r.ChatID, r.MessageID, r.Support.VotedAt, r.Threshold, r.Score-r.Support.Points,
		r.ReactionsNeg, r.RepliesPos, r.RepliesNeg, r.StopWordPenalty).Scan(&ok)
	return ok, err
}
