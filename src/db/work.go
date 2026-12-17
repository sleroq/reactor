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
 SELECT chatId,id FROM messages WHERE chatId=? AND sentDate>=?`, chat, since)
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
		if newest > p.After {
			if _, err = tx.Exec(`UPDATE history_head SET newest=? WHERE chatId=?`, newest, chat); err != nil {
				return err
			}
		}
		if oldest > p.After+1 {
			_, err = tx.Exec(`INSERT INTO history_pages(chatId,afterID,beforeID) VALUES(?,?,?)`, chat, p.After, oldest)
		}
	case oldest <= p.After+1:
		_, err = tx.Exec(`DELETE FROM history_pages WHERE chatId=? AND afterID=?`, chat, p.After)
	default:
		_, err = tx.Exec(`UPDATE history_pages SET beforeID=? WHERE chatId=? AND afterID=?`, oldest, chat, p.After)
	}
	if err != nil {
		return errors.Wrap(err, "checkpoint history page")
	}
	return tx.Commit()
}

func DueRatings(db *sql.DB, chat int64, now, cutoff time.Time, recent bool) ([]Message, error) {
	rows, err := db.Query(`SELECT m.* FROM rating_queue q JOIN messages m ON m.chatId=q.chatId AND m.id=q.messageId
 WHERE q.chatId=? AND q.due<=? AND (m.sentDate>=?)=? ORDER BY q.due,m.id DESC LIMIT 90`, chat, now.Unix(), cutoff, recent)
	if err != nil {
		return nil, err
	}
	return ScanMessageRows(rows)
}

func FinishRating(db *sql.DB, msg Message, next time.Time) error {
	if next.IsZero() {
		_, err := db.Exec(`DELETE FROM rating_queue WHERE chatId=? AND messageId=?`, msg.ChatID, msg.ID)
		return err
	}
	_, err := db.Exec(`UPDATE rating_queue SET due=? WHERE chatId=? AND messageId=?`, next.Unix(), msg.ChatID, msg.ID)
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

func Lag(db *sql.DB, chat int64) (time.Duration, error) {
	var lag int64
	err := db.QueryRow(`SELECT max(0,unixepoch()-coalesce(min(t),unixepoch())) FROM (
 SELECT min(due) AS t FROM rating_queue WHERE chatId=? UNION ALL SELECT min(started) FROM history_pages WHERE chatId=?)`, chat, chat).Scan(&lag)
	return time.Duration(lag) * time.Second, err
}
