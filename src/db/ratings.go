package db

import (
	"context"
	"database/sql"
	"time"
)

type RatingBreakdown struct {
	Score, ReactionsPos, ReactionsNeg    int
	CritiqueNeg, SympathyNeg             int
	PositiveReplies, NegativeReplies     int
	RepliesPos, RepliesNeg, RepliesBonus int
	StopWordPenalty                      int
}

type Rating struct {
	Support Support
	RatingBreakdown
	ChatID      int64
	MessageID   int
	GroupedID   int64
	Category    string
	Threshold   *int
	EvaluatedAt int64
}

const writeRating = `INSERT INTO message_ratings
 (chatId,messageId,groupedId,category,peakScore,lastScore,lastThreshold,
 reactionsPos,reactionsNeg,critiqueNeg,sympathyNeg,positiveReplies,negativeReplies,
 repliesPos,repliesNeg,repliesBonus,stopWordPenalty,evaluatedAt)
 VALUES(?1,?2,?3,?4,?5,?5,?6,?7,?8,?9,?10,?11,?12,?13,?14,?15,?16,?17)
 ON CONFLICT(chatId,messageId) DO UPDATE SET category=excluded.category,
 lastScore=excluded.lastScore,lastThreshold=coalesce(excluded.lastThreshold,lastThreshold),
 reactionsPos=excluded.reactionsPos,reactionsNeg=excluded.reactionsNeg,
 critiqueNeg=excluded.critiqueNeg,sympathyNeg=excluded.sympathyNeg,
 positiveReplies=excluded.positiveReplies,negativeReplies=excluded.negativeReplies,
 repliesPos=excluded.repliesPos,repliesNeg=excluded.repliesNeg,
 repliesBonus=excluded.repliesBonus,stopWordPenalty=excluded.stopWordPenalty,evaluatedAt=excluded.evaluatedAt`

// Live observations accumulate peaks; corrections replace peaks from obsolete scoring rules.
const (
	upsertRating    = writeRating + `,peakScore=max(peakScore,excluded.peakScore)`
	recomputeRating = writeRating + `,peakScore=excluded.peakScore`
)

func (r Rating) args() []any {
	return []any{r.ChatID, r.MessageID, r.GroupedID, r.Category, r.Score, r.Threshold,
		r.ReactionsPos, r.ReactionsNeg, r.CritiqueNeg, r.SympathyNeg, r.PositiveReplies, r.NegativeReplies,
		r.RepliesPos, r.RepliesNeg, r.RepliesBonus, r.StopWordPenalty, r.EvaluatedAt}
}

// Source history is read newest first. An earlier album member can arrive
// on a later page after the previous first member was rated or forwarded.
func rekeyAlbum(tx *sql.Tx, msg Message) error {
	var previous sql.NullInt64
	err := tx.QueryRow(`SELECT min(id) FROM messages WHERE chatId=? AND groupedId=? AND id!=?`,
		msg.ChatID, msg.GroupedID, msg.ID).Scan(&previous)
	if err != nil || !previous.Valid || previous.Int64 <= int64(msg.ID) {
		return err
	}
	for _, query := range []string{
		`UPDATE message_ratings SET messageId=? WHERE chatId=? AND messageId=?`,
		`UPDATE forwards SET messageId=? WHERE chatId=? AND messageId=?`,
		`UPDATE channel_posts SET sourceMessageId=? WHERE sourceChatId=? AND sourceMessageId=?`,
	} {
		if _, err := tx.Exec(query, msg.ID, msg.ChatID, previous.Int64); err != nil {
			return err
		}
	}
	return nil
}

func SaveRating(db *sql.DB, r Rating) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := saveRating(tx, r, false); err != nil {
		return err
	}
	return tx.Commit()
}

func saveRating(tx *sql.Tx, r Rating, publishing bool) error {
	if r.GroupedID != 0 {
		const first = `SELECT min(id) FROM messages WHERE chatId=? AND groupedId=?`
		if err := tx.QueryRow(first, r.ChatID, r.GroupedID).Scan(&r.MessageID); err != nil {
			return err
		}
	}
	if publishing || r.Support.ScoutIDs != nil {
		if err := saveSupport(tx, r, publishing); err != nil {
			return err
		}
	}
	_, err := tx.Exec(upsertRating, r.args()...)
	return err
}

type ThresholdSample struct {
	Text, Photo, Forward, Count int
}

func SaveThresholds(db *sql.DB, chat int64, at time.Time, s ThresholdSample, estimated bool) error {
	// Never replace a measured sample with an estimate, even on a restart.
	_, err := db.Exec(`INSERT INTO threshold_history(chatId,recordedAt,textThreshold,photoThreshold,forwardThreshold,sampleCount,estimated)
 SELECT ?1,?2,?3,?4,?5,?6,?7 WHERE NOT ?7 OR NOT EXISTS (
 SELECT 1 FROM threshold_history WHERE chatId=?1 AND recordedAt>=?2-43200 AND recordedAt<?2+43200)
 ON CONFLICT(chatId,recordedAt) DO UPDATE SET textThreshold=excluded.textThreshold,photoThreshold=excluded.photoThreshold,
 forwardThreshold=excluded.forwardThreshold,sampleCount=excluded.sampleCount,estimated=excluded.estimated`,
		chat, at.Unix(), s.Text, s.Photo, s.Forward, s.Count, estimated)
	return err
}

// Include historical forwards from sources that are no longer watched.
func LegacyChats(ctx context.Context, db *sql.DB) (map[int64]bool, error) {
	const query = `SELECT chatId FROM messages WHERE forwarded=1 UNION SELECT chatId FROM message_ratings`
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	chats := make(map[int64]bool)
	for rows.Next() {
		var chat int64
		if err := rows.Scan(&chat); err != nil {
			return nil, err
		}
		chats[chat] = false
	}
	return chats, rows.Err()
}

// Read one bounded ID range, including replies outside it. All cursors close
// before writing so the single writer connection is never acquired twice.
func LegacyBatch(db *sql.DB, chat int64, after int) ([]Message, []Reaction, []Message, error) {
	rows, err := db.Query(`SELECT * FROM live_messages WHERE chatId=? AND id>? ORDER BY id LIMIT 2000`, chat, after)
	if err != nil {
		return nil, nil, nil, err
	}
	messages, err := ScanMessageRows(rows)
	if err != nil || len(messages) == 0 {
		return nil, nil, nil, err
	}
	last := messages[len(messages)-1].ID
	const batchReactions = selectReactions + `WHERE chatId=? AND messageId>? AND messageId<=? AND ` + sourceReaction
	rows, err = db.Query(batchReactions, chat, after, last)
	if err != nil {
		return nil, nil, nil, err
	}
	reactions, err := scanReactions(rows)
	if err != nil {
		return nil, nil, nil, err
	}
	rows, err = db.Query(`SELECT * FROM live_messages WHERE chatId=? AND replyTo>? AND replyTo<=?`, chat, after, last)
	if err != nil {
		return nil, nil, nil, err
	}
	replies, err := ScanMessageRows(rows)
	return messages, reactions, replies, err
}

func LegacyRatingIDs(db *sql.DB, chat int64, watched bool) (map[int]bool, error) {
	rows, err := db.Query(`SELECT messageId FROM message_ratings WHERE chatId=?1
		UNION SELECT messageId FROM held_posts WHERE chatId=?1 AND ?2`, chat, watched)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	ids := make(map[int]bool)
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// RatedParentIDs expands affected albums so we can reselect their strongest member.
func RatedParentIDs(db *sql.DB, chatID int64, ids []int) (map[int]int, error) {
	const query = `WITH affected AS (
		SELECT DISTINCT CASE WHEN m.groupedId!=0 THEN
			(SELECT min(id) FROM messages WHERE chatId=?1 AND groupedId=m.groupedId)
			ELSE m.id END AS parentId
		FROM messages m WHERE m.chatId=?1 AND m.id IN (SELECT value FROM json_each(?2))
	)
	SELECT r.messageId, r.messageId FROM affected a JOIN message_ratings r ON r.chatId=?1 AND r.messageId=a.parentId
	UNION ALL
	SELECT m.id, r.messageId FROM affected a JOIN message_ratings r ON r.chatId=?1 AND r.messageId=a.parentId
	JOIN messages m ON m.chatId=?1 AND m.groupedId=r.groupedId
	WHERE r.groupedId!=0 AND m.id!=r.messageId`
	rows, err := queryMessageIDs(db, query, chatID, ids)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	parents := make(map[int]int)
	for rows.Next() {
		var id, parent int
		if err := rows.Scan(&id, &parent); err != nil {
			return nil, err
		}
		parents[id] = parent
	}
	return parents, rows.Err()
}

func SaveLegacyBatch(db *sql.DB, ratings, forwards []Rating, destination string, channel int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(recomputeRating)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, r := range ratings {
		if _, err := stmt.Exec(r.args()...); err != nil {
			return err
		}
	}
	for _, r := range forwards {
		_, err := tx.Exec(`INSERT OR IGNORE INTO forwards(chatId,messageId,groupedId,destination,destChannelId,category,score)
 SELECT ?1,?2,?3,?4,?5,?6,?7 WHERE NOT EXISTS (SELECT 1 FROM forwards WHERE chatId=?1 AND messageId=?2)`,
			r.ChatID, r.MessageID, r.GroupedID, destination, channel, r.Category, r.Score)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
