package db

import (
	"database/sql"
	"time"

	"github.com/go-faster/errors"
)

func setupWork(db *sql.DB) error {
	_, err := db.Exec(`
 CREATE TABLE IF NOT EXISTS rating_queue (
  chatId INTEGER NOT NULL, messageId INTEGER NOT NULL,
  due INTEGER NOT NULL DEFAULT (unixepoch()+15),
  PRIMARY KEY(chatId,messageId));
 CREATE INDEX IF NOT EXISTS ratings_due ON rating_queue(chatId,due);
 CREATE TABLE IF NOT EXISTS held_posts (
  chatId INTEGER NOT NULL, messageId INTEGER NOT NULL, rating INTEGER NOT NULL,
  PRIMARY KEY(chatId,messageId));
 CREATE TABLE IF NOT EXISTS history_head (
  chatId INTEGER PRIMARY KEY, newest INTEGER NOT NULL, since INTEGER NOT NULL, reviewBefore INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS history_pages (
  chatId INTEGER NOT NULL, afterID INTEGER NOT NULL, beforeID INTEGER NOT NULL,
  started INTEGER NOT NULL DEFAULT (unixepoch()),
  PRIMARY KEY(chatId,afterID));
 CREATE TABLE IF NOT EXISTS history_progress (
  chatId INTEGER PRIMARY KEY, advanced INTEGER NOT NULL);
 INSERT OR IGNORE INTO history_progress SELECT chatId,unixepoch() FROM history_pages;
 CREATE INDEX IF NOT EXISTS messages_chat_reply ON messages(chatId,replyTo);
 CREATE INDEX IF NOT EXISTS messages_chat_id ON messages(chatId,id);
 `)
	return err
}

// Start at the oldest known message on migration. Old checked_messages rows
// do not prove Telegram returned the requested messages. For a new source,
// only bootstrap the configured monitoring window.
func InitHistory(db *sql.DB, chat int64, since time.Time) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	r, err := tx.Exec(`INSERT OR IGNORE INTO history_head
 SELECT ?,0,min(?,coalesce(unixepoch(min(sentDate)),?)),? FROM messages WHERE chatId=?`,
		chat, since.Unix(), since.Unix(), since.Unix(), chat)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		_, err = tx.Exec(`INSERT OR IGNORE INTO rating_queue(chatId,messageId)
 SELECT chatId,id FROM live_messages WHERE chatId=? AND sentDate>=?`, chat, since)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

type HistoryPage struct {
	After, Before int
	Since         int64
}

func NextPage(db *sql.DB, chat int64, backfill bool) (HistoryPage, error) {
	var p HistoryPage
	var err error
	if backfill {
		err = db.QueryRow(`SELECT afterID,beforeID,since FROM history_pages JOIN history_head USING(chatId)
 WHERE chatId=? ORDER BY afterID DESC LIMIT 1`, chat).Scan(&p.After, &p.Before, &p.Since)
	} else {
		err = db.QueryRow(`SELECT newest,since FROM history_head WHERE chatId=?`, chat).Scan(&p.After, &p.Since)
	}
	return p, err
}

// Save messages first. A crash before this transaction just replays the page.
// A new high-water mark never discards the unvisited interval below it.
func AdvancePage(db *sql.DB, chat int64, p HistoryPage, newest, oldest int) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	switch {
	case p.Before == 0:
		err = advanceHead(tx, chat, p.After, newest, oldest)
	case oldest <= p.After+1:
		_, err = tx.Exec(`DELETE FROM history_pages WHERE chatId=? AND afterID=?`, chat, p.After)
	default:
		_, err = tx.Exec(`UPDATE history_pages SET beforeID=? WHERE chatId=? AND afterID=?`, oldest, chat, p.After)
	}
	if err != nil {
		return errors.Errorf("checkpoint history page: %w", err)
	}
	// Polling the head (including discovering a new gap) is not backfill progress.
	if p.Before != 0 {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO history_progress VALUES(?,unixepoch())`, chat); err != nil {
			return errors.Errorf("record history progress: %w", err)
		}
	}
	return tx.Commit()
}

func advanceHead(tx *sql.Tx, chat int64, after, newest, oldest int) error {
	if newest <= after {
		return nil
	}
	if _, err := tx.Exec(`UPDATE history_head SET newest=? WHERE chatId=?`, newest, chat); err != nil {
		return err
	}
	if oldest > after+1 {
		_, err := tx.Exec(`INSERT INTO history_pages(chatId,afterID,beforeID) VALUES(?,?,?)`, chat, after, oldest)
		return err
	}
	return nil
}

func DueRatings(db *sql.DB, chat int64, now, cutoff time.Time, recent bool) ([]Message, error) {
	rows, err := db.Query(`SELECT m.*,q.rowid,
 EXISTS(SELECT 1 FROM message_ratings r WHERE r.chatId=m.chatId AND r.messageId=m.id)
 FROM rating_queue q JOIN messages m ON m.chatId=q.chatId AND m.id=q.messageId
 WHERE q.chatId=? AND q.due<=? AND (m.sentDate>=?)=? ORDER BY q.due,m.id DESC LIMIT 90`, chat, now.Unix(), cutoff, recent)
	if err != nil {
		return nil, err
	}
	return scanMessageRows(rows, true)
}

// A deleted reply replaces the parent's queue row. Don't let an older
// in-flight rating postpone or cancel that new pass.
func FinishRating(db *sql.DB, msg Message, next time.Time) error {
	if next.IsZero() {
		_, err := db.Exec(`DELETE FROM rating_queue WHERE chatId=? AND messageId=? AND (?3=0 OR rowid=?3)`,
			msg.ChatID, msg.ID, msg.ratingJob)
		return err
	}
	_, err := db.Exec(`UPDATE rating_queue SET due=? WHERE chatId=? AND messageId=? AND (?4=0 OR rowid=?4)`,
		next.Unix(), msg.ChatID, msg.ID, msg.ratingJob)
	return err
}

// The review cutoff is fixed at migration. A future outage must not turn a
// fresh post into a legacy post simply because recovery took too long.
func HoldHistorical(db *sql.DB, msg Message, rating int) (bool, error) {
	r, err := db.Exec(`INSERT OR REPLACE INTO held_posts
 SELECT chatId,?,? FROM history_head WHERE chatId=? AND reviewBefore>?`,
		msg.ID, rating, msg.ChatID, msg.SentDate.Unix())
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n > 0, err
}

type WorkStats struct {
	LiveDue         int64
	HistoryStarted  int64
	HistoryAdvanced int64
	PendingIDs      int64
}

// Classify ratings at their due time so an overdue live post cannot age out of
// the alert. ID ranges include deleted and service messages, not just posts.
func ReadWorkStats(db *sql.DB, chat int64, narrow time.Duration) (WorkStats, error) {
	var stats WorkStats
	err := db.QueryRow(`SELECT
 (SELECT coalesce(min(q.due),0) FROM rating_queue q JOIN messages m
  ON m.chatId=q.chatId AND m.id=q.messageId
  WHERE q.chatId=?1 AND q.due<=unixepoch() AND unixepoch(m.sentDate)>=q.due-?2),
 coalesce(min(started),0),coalesce(max(advanced),0),coalesce(sum(beforeID-afterID-1),0)
 FROM history_pages LEFT JOIN history_progress USING(chatId) WHERE chatId=?1`,
		chat, int64(narrow/time.Second)).Scan(&stats.LiveDue, &stats.HistoryStarted, &stats.HistoryAdvanced, &stats.PendingIDs)
	return stats, err
}
