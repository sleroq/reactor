package db

import (
	"context"
	"database/sql"
)

type ForwardDecision struct {
	ChatID                      int64
	MessageID, Score, Threshold int
	Cutoff                      int64
}

// Album rows point to the first member, not necessarily the one that qualified.
// A delivery time can bound replay when the original queue time is unavailable.
func UntimedForwards(ctx context.Context, db *sql.DB) ([]ForwardDecision, error) {
	rows, err := db.QueryContext(ctx, `SELECT f.chatId,f.messageId,f.score,f.threshold,
 min(coalesce(s.decidedAt,f.forwardedAt))
 FROM forwards f JOIN live_messages m ON m.chatId=f.chatId AND m.id=f.messageId
 LEFT JOIN post_support s ON s.chatId=f.chatId AND s.groupedId=0 AND s.singleId=f.messageId
 WHERE f.groupedId=0 AND m.groupedId=0 AND s.thresholdReachedAt IS NULL
 AND f.score>f.threshold AND coalesce(s.decidedAt,f.forwardedAt) >= unixepoch(m.sentDate)
 GROUP BY f.chatId,f.messageId
 HAVING min(f.score)=max(f.score) AND min(f.threshold)=max(f.threshold)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var decisions []ForwardDecision
	for rows.Next() {
		var d ForwardDecision
		if err := rows.Scan(&d.ChatID, &d.MessageID, &d.Score, &d.Threshold, &d.Cutoff); err != nil {
			return nil, err
		}
		decisions = append(decisions, d)
	}
	return decisions, rows.Err()
}

func SaveThresholdTime(ctx context.Context, db *sql.DB, d ForwardDecision, at int64) error {
	_, err := db.ExecContext(ctx, `INSERT INTO post_support(chatId,groupedId,singleId,scoutIds,thresholdReachedAt)
 VALUES(?,0,?,'null',?) ON CONFLICT(chatId,groupedId,singleId) DO UPDATE SET
 thresholdReachedAt=excluded.thresholdReachedAt WHERE post_support.thresholdReachedAt IS NULL`,
		d.ChatID, d.MessageID, at)
	return err
}
