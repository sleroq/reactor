package db

import (
	"context"
	"database/sql"
	"time"

	"github.com/go-faster/errors"
)

func setupStats(db *sql.DB) error {
	_, err := db.Exec(`
CREATE TABLE IF NOT EXISTS forwards (
 chatId INTEGER NOT NULL, messageId INTEGER NOT NULL, groupedId INTEGER NOT NULL DEFAULT 0,
 destination TEXT NOT NULL, destChannelId INTEGER NOT NULL DEFAULT 0, destMessageId INTEGER NOT NULL DEFAULT 0,
 forwardedAt INTEGER, category TEXT NOT NULL, score INTEGER, threshold INTEGER, noQuote INTEGER NOT NULL DEFAULT 1,
 PRIMARY KEY(chatId,messageId,destination));
CREATE INDEX IF NOT EXISTS forwards_dest ON forwards(destChannelId,destMessageId);
CREATE TABLE IF NOT EXISTS message_ratings (
 chatId INTEGER NOT NULL, messageId INTEGER NOT NULL, groupedId INTEGER NOT NULL DEFAULT 0,
 category TEXT NOT NULL, peakScore INTEGER NOT NULL, lastScore INTEGER NOT NULL, lastThreshold INTEGER,
 reactionsPos INTEGER NOT NULL DEFAULT 0, reactionsNeg INTEGER NOT NULL DEFAULT 0,
 positiveReplies INTEGER NOT NULL DEFAULT 0, repliesBonus INTEGER NOT NULL DEFAULT 0,
 stopWordPenalty INTEGER NOT NULL DEFAULT 0, evaluatedAt INTEGER NOT NULL,
 negativeReplies INTEGER NOT NULL DEFAULT 0, repliesPos INTEGER NOT NULL DEFAULT 0, repliesNeg INTEGER NOT NULL DEFAULT 0,
 critiqueNeg INTEGER NOT NULL DEFAULT 0, sympathyNeg INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(chatId,messageId));
CREATE INDEX IF NOT EXISTS message_ratings_chat_peak ON message_ratings(chatId,peakScore);
CREATE TABLE IF NOT EXISTS threshold_history (
 chatId INTEGER NOT NULL, recordedAt INTEGER NOT NULL, textThreshold INTEGER NOT NULL,
 photoThreshold INTEGER NOT NULL, forwardThreshold INTEGER NOT NULL, sampleCount INTEGER NOT NULL,
 estimated INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(chatId,recordedAt));
CREATE TABLE IF NOT EXISTS channel_posts (
 destChannelId INTEGER NOT NULL, destMessageId INTEGER NOT NULL, groupedId INTEGER NOT NULL DEFAULT 0,
 postedAt INTEGER NOT NULL, sourceChatId INTEGER NOT NULL DEFAULT 0, sourceMessageId INTEGER NOT NULL DEFAULT 0,
 matchMethod TEXT NOT NULL DEFAULT '', views INTEGER NOT NULL DEFAULT 0, forwardsCount INTEGER NOT NULL DEFAULT 0,
 reactionsTotal INTEGER NOT NULL DEFAULT 0, reactionsJson TEXT NOT NULL DEFAULT '{}',
 reactionsUpdatedAt INTEGER NOT NULL DEFAULT 0, nextCheckAt INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(destChannelId,destMessageId));
CREATE INDEX IF NOT EXISTS channel_posts_source ON channel_posts(sourceChatId,sourceMessageId);
CREATE INDEX IF NOT EXISTS channel_posts_due ON channel_posts(destChannelId,nextCheckAt);
CREATE TABLE IF NOT EXISTS channel_album_items (
 destChannelId INTEGER NOT NULL, destMessageId INTEGER NOT NULL, memberId INTEGER NOT NULL,
 PRIMARY KEY(destChannelId,destMessageId,memberId));
CREATE INDEX IF NOT EXISTS messages_post_time ON messages(unixepoch(sentDate));
CREATE TABLE IF NOT EXISTS channel_backfill_state (
 destChannelId INTEGER PRIMARY KEY, backfillDone INTEGER NOT NULL DEFAULT 0,
 oldestMessageId INTEGER NOT NULL DEFAULT 0, newestMessageId INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS backfill_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`)
	if err != nil {
		return err
	}

	const query = `SELECT EXISTS(SELECT 1 FROM pragma_table_info('message_ratings') WHERE name = ? COLLATE NOCASE)`
	for _, column := range []string{"negativeReplies", "repliesPos", "repliesNeg", "critiqueNeg", "sympathyNeg"} {
		var exists bool
		if err := db.QueryRow(query, column).Scan(&exists); err != nil {
			return errors.Errorf("checking rating columns: %w", err)
		}
		if !exists {
			if _, err := db.Exec(`ALTER TABLE message_ratings ADD COLUMN ` + column + ` INTEGER NOT NULL DEFAULT 0`); err != nil {
				return errors.Errorf("adding message_ratings.%s: %w", column, err)
			}
		}
	}
	return nil
}

// Keep one post's reactions in insertion order, with a bounded window of context scores.
func VisitVoterReactions(ctx context.Context, tx *sql.Tx, chat int64, visit func([]Reaction, map[string]EmojiScoreEntry)) error {
	const query = `SELECT r.messageId,r.userId,coalesce(r.emoticon,''),coalesce(r.documentId,0),r.sentDate,m.sentDate
 FROM reactions r JOIN live_messages m ON m.chatId=r.chatId AND m.id=r.messageId
 WHERE r.chatId=? AND r.userId>0 AND r.userId!=m.userId AND ` + sourceReaction + `
 AND NOT EXISTS (SELECT 1 FROM ignored_users iu WHERE iu.userId = r.userId)
 ORDER BY r.messageId,r.rowid`
	rows, err := tx.QueryContext(ctx, query, chat)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var reactions []Reaction
	var contexts map[int]map[string]EmojiScoreEntry
	var end int
	for rows.Next() {
		r, err := scanVoterReaction(rows)
		if err != nil {
			return err
		}
		if len(reactions) > 0 && reactions[0].MessageID != r.MessageID {
			visit(reactions, contexts[reactions[0].MessageID])
			reactions = reactions[:0]
		}
		if r.MessageID > end {
			end = r.MessageID + 9999
			contexts, err = GetReactionContextScoresForRange(tx, chat, r.MessageID-1, end)
			if err != nil {
				return err
			}
		}
		reactions = append(reactions, r)
	}
	if len(reactions) > 0 {
		visit(reactions, contexts[reactions[0].MessageID])
	}
	return rows.Err()
}

func scanVoterReaction(rows *sql.Rows) (Reaction, error) {
	var r Reaction
	var parentDate time.Time
	if err := rows.Scan(&r.MessageID, &r.UserID, &r.Emoticon, &r.DocumentID, &r.SentDate, &parentDate); err != nil {
		return Reaction{}, err
	}
	if r.SentDate.IsZero() || r.SentDate.Unix() == 0 {
		r.SentDate = parentDate
	}
	return r, nil
}

func VisitVoterReplies(ctx context.Context, tx *sql.Tx, chat int64, visit func(time.Time, int64, int)) error {
	const query = `SELECT rep.sentDate,rep.userId,rs.score FROM reply_scores rs
 JOIN live_messages rep ON rep.chatId=rs.chatId AND rep.id=rs.messageId
 JOIN live_messages par ON par.chatId=rs.chatId AND par.id=rs.parentId
 WHERE rs.chatId=? AND rs.score!=0 AND rep.userId>0 AND rep.userId!=par.userId
 AND NOT EXISTS (SELECT 1 FROM ignored_users iu WHERE iu.userId = rep.userId)
 AND NOT (rs.promptVersion < 2 AND rs.score = -4)`
	rows, err := tx.QueryContext(ctx, query, chat)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var sent time.Time
		var userID int64
		var points int
		if err := rows.Scan(&sent, &userID, &points); err != nil {
			return err
		}
		visit(sent, userID, points)
	}
	return rows.Err()
}
