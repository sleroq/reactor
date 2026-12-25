package db

import (
	"database/sql"
	"time"

	"github.com/go-faster/errors"
)

func SetupDeliveries(db *sql.DB) error {
	_, err := db.Exec(`
		create table if not exists quote_channels (
			channelId integer primary key check (channelId > 0),
			title text not null,
			username text not null
		);
		create table if not exists post_support (
 chatId integer not null, groupedId integer not null, singleId integer not null,
 scoutIds text not null, closerId integer, decidedAt integer, thresholdReachedAt integer, decisionRepliesBonus integer,
 primary key(chatId, groupedId, singleId)
 );
 create index if not exists messages_album on messages(chatId, groupedId, id);
		create table if not exists pending_deliveries (
			chatId integer not null,
			groupedId integer not null,
			singleId integer not null,
			destination text not null,
			messageId integer not null,
			randomId integer not null default (random()),
			noQuote integer not null,
			primary key (chatId, groupedId, singleId, destination, messageId)
		);`)
	if err != nil {
		return err
	}

	for _, column := range []struct{ table, name, kind string }{
		{"pending_deliveries", "category", "text"},
		{"pending_deliveries", "score", "integer"},
		{"pending_deliveries", "threshold", "integer"},
		{"post_support", "thresholdReachedAt", "integer"},
		{"post_support", "decisionRepliesBonus", "integer"},
	} {
		var exists bool
		const hasColumn = `select exists(select 1 from pragma_table_info(?) where name = ?)`
		if err := db.QueryRow(hasColumn, column.table, column.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := db.Exec(`alter table ` + column.table + ` add column ` + column.name + ` ` + column.kind); err != nil {
				return errors.Errorf("adding %s.%s: %w", column.table, column.name, err)
			}
		}
	}
	return nil
}

type Delivery struct {
	Destination      string
	Messages         []Message
	RandomIDs        []int64
	NoQuote          bool
	Category         string
	Score, Threshold *int
}

// A nonzero groupedId identifies the whole album; otherwise use the message ID.
func singleID(msg Message) int {
	if msg.GroupedID != 0 {
		return 0
	}
	return msg.ID
}

const sameBatch = `chatId = ?1 and groupedId = ?2 and singleId = ?3`

func members(msg Message) string {
	if msg.GroupedID == 0 {
		return `chatId = ?1 and groupedId = ?2 and id = ?3`
	}
	return `chatId = ?1 and groupedId = ?2`
}

// QueueDeliveries freezes attribution, destinations and ordered members on first
// eligibility. While any rows remain, missing destinations already succeeded.
func QueueDeliveries(db *sql.DB, msg Message, destinations []string, rating Rating) ([]Delivery, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := queueBatch(tx, msg, destinations, rating); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return pendingDeliveries(db, sameBatch, msg.ChatID, msg.GroupedID, singleID(msg))
}

func queueBatch(tx *sql.Tx, msg Message, destinations []string, rating Rating) error {
	single := singleID(msg)
	var pending, forwarded bool
	err := tx.QueryRow(`select exists(select 1 from pending_deliveries where `+sameBatch+`),
		exists(select 1 from messages where `+members(msg)+` and forwarded = 1)`,
		msg.ChatID, msg.GroupedID, single).Scan(&pending, &forwarded)
	if err != nil {
		return err
	}
	if pending {
		// Reuse the original random IDs even if a different member triggered the retry.
		return nil
	}
	if forwarded {
		// Legacy versions marked only the member that passed the threshold.
		return markForwarded(tx, msg)
	}
	if len(destinations) == 0 {
		return errors.New("no forwarding destinations")
	}
	for _, dest := range destinations {
		_, err = tx.Exec(`insert into pending_deliveries(chatId, groupedId, singleId, destination, messageId, noQuote, category, score, threshold)
				select chatId, groupedId, ?3, ?4, id,
					not exists(select 1 from quote_channels where channelId = ?5), ?6, ?7, ?8
				from live_messages where `+members(msg)+` on conflict do nothing`,
			msg.ChatID, msg.GroupedID, single, dest, msg.FwdFromChannel, rating.Category, rating.Score, rating.Threshold)
		if err != nil {
			return err
		}
	}
	rating.ChatID, rating.MessageID, rating.GroupedID = msg.ChatID, msg.ID, msg.GroupedID
	return saveRating(tx, rating, true)
}

func PendingDeliveries(db *sql.DB, chatID int64) ([]Delivery, error) {
	return pendingDeliveries(db, "chatId = ?", chatID)
}

func pendingDeliveries(db *sql.DB, filter string, args ...any) ([]Delivery, error) {
	rows, err := db.Query(`select chatId, groupedId, singleId, destination, messageId, randomId, noQuote, coalesce(category,''), score, threshold
		from pending_deliveries where `+filter+` order by groupedId, singleId, destination, messageId`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var deliveries []Delivery
	type key struct {
		group  int64
		single int
		dest   string
	}
	var last key
	for rows.Next() {
		var k key
		var msg Message
		var randomID int64
		var delivery Delivery
		if err := rows.Scan(&msg.ChatID, &k.group, &k.single, &k.dest, &msg.ID, &randomID,
			&delivery.NoQuote, &delivery.Category, &delivery.Score, &delivery.Threshold); err != nil {
			return nil, err
		}
		msg.GroupedID = k.group
		if len(deliveries) == 0 || k != last {
			delivery.Destination = k.dest
			deliveries = append(deliveries, delivery)
			last = k
		}
		d := &deliveries[len(deliveries)-1]
		d.Messages = append(d.Messages, msg)
		d.RandomIDs = append(d.RandomIDs, randomID)
	}
	return deliveries, rows.Err()
}

func CompleteDelivery(db *sql.DB, d Delivery, channelID int64, ids []int) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	msg := d.Messages[0]
	if msg.GroupedID != 0 {
		// Members are frozen at queue time, but history may have since
		// discovered an earlier source ID for this album.
		const first = `SELECT min(id) FROM messages WHERE chatId=? AND groupedId=?`
		if err := tx.QueryRow(first, msg.ChatID, msg.GroupedID).Scan(&msg.ID); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`delete from pending_deliveries where `+sameBatch+` and destination = ?`,
		msg.ChatID, msg.GroupedID, singleID(msg), d.Destination)
	if err != nil {
		return err
	}

	var messageID int
	if len(ids) > 0 {
		messageID = ids[0]
	}
	now := time.Now()
	_, err = tx.Exec(`insert into forwards(chatId, messageId, groupedId, destination, destChannelId, destMessageId,
		forwardedAt, category, score, threshold, noQuote) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	on conflict(chatId, messageId, destination) do update set
		destChannelId = excluded.destChannelId, destMessageId = excluded.destMessageId,
		forwardedAt = excluded.forwardedAt, category = excluded.category, score = excluded.score,
		threshold = excluded.threshold, noQuote = excluded.noQuote`,
		msg.ChatID, msg.ID, msg.GroupedID, d.Destination, channelID, messageID, now.Unix(), d.Category, d.Score, d.Threshold, d.NoQuote)
	if err != nil {
		return errors.Errorf("saving forward: %w", err)
	}

	if err := linkLivePost(tx, msg, channelID, messageID, ids, now); err != nil {
		return err
	}
	if err := markForwarded(tx, msg); err != nil {
		return err
	}
	return tx.Commit()
}

func linkLivePost(tx *sql.Tx, msg Message, channelID int64, messageID int, ids []int, now time.Time) error {
	if channelID == 0 || messageID == 0 {
		return nil
	}
	_, err := tx.Exec(`insert into channel_posts(destChannelId, destMessageId, postedAt, sourceChatId, sourceMessageId, matchMethod, nextCheckAt)
		values (?, ?, ?, ?, ?, 'live', ?)
		on conflict(destChannelId, destMessageId) do update set
			sourceChatId = excluded.sourceChatId, sourceMessageId = excluded.sourceMessageId, matchMethod = 'live'`,
		channelID, messageID, now.Unix(), msg.ChatID, msg.ID, now.Add(15*time.Minute).Unix())
	if err != nil {
		return errors.Errorf("linking channel post: %w", err)
	}
	return saveAlbumMembers(tx, channelID, messageID, ids)
}

func markForwarded(tx *sql.Tx, msg Message) error {
	single := singleID(msg)
	_, err := tx.Exec(`update messages set forwarded = 1 where `+members(msg)+`
		and not exists(select 1 from pending_deliveries where `+sameBatch+`)`,
		msg.ChatID, msg.GroupedID, single)
	return err
}
