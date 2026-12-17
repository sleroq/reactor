package db

import (
	"database/sql"

	"github.com/go-faster/errors"
)

func SetupDeliveries(db *sql.DB) error {
	_, err := db.Exec(`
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
	return err
}

type Delivery struct {
	Destination string
	Messages    []Message
	RandomIDs   []int64
	NoQuote     bool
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

// QueueDeliveries freezes the destination list and ordered members on first
// eligibility. While any rows remain, missing destinations already succeeded.
func QueueDeliveries(db *sql.DB, msg Message, destinations []string, noQuote bool) ([]Delivery, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	single := singleID(msg)
	var pending, forwarded bool
	err = tx.QueryRow(`select exists(select 1 from pending_deliveries where `+sameBatch+`),
		exists(select 1 from messages where `+members(msg)+` and forwarded = 1)`,
		msg.ChatID, msg.GroupedID, single).Scan(&pending, &forwarded)
	if err != nil {
		return nil, err
	}
	switch {
	case pending: // Reuse the original random IDs even if a different member triggered the retry.
	case forwarded:
		// Legacy versions marked only the member that passed the threshold.
		if err := markForwarded(tx, msg); err != nil {
			return nil, err
		}
	case len(destinations) == 0:
		return nil, errors.New("no forwarding destinations")
	default:
		for _, dest := range destinations {
			_, err = tx.Exec(`insert into pending_deliveries(chatId, groupedId, singleId, destination, messageId, noQuote)
				select chatId, groupedId, ?3, ?4, id, ?5 from messages where `+members(msg)+` on conflict do nothing`,
				msg.ChatID, msg.GroupedID, single, dest, noQuote)
			if err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return pendingDeliveries(db, sameBatch, msg.ChatID, msg.GroupedID, single)
}

func PendingDeliveries(db *sql.DB, chatID int64) ([]Delivery, error) {
	return pendingDeliveries(db, "chatId = ?", chatID)
}

func pendingDeliveries(db *sql.DB, filter string, args ...any) ([]Delivery, error) {
	rows, err := db.Query(`select chatId, groupedId, singleId, destination, messageId, randomId, noQuote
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
		var noQuote bool
		if err := rows.Scan(&msg.ChatID, &k.group, &k.single, &k.dest, &msg.ID, &randomID, &noQuote); err != nil {
			return nil, err
		}
		msg.GroupedID = k.group
		if len(deliveries) == 0 || k != last {
			deliveries = append(deliveries, Delivery{Destination: k.dest, NoQuote: noQuote})
			last = k
		}
		d := &deliveries[len(deliveries)-1]
		d.Messages = append(d.Messages, msg)
		d.RandomIDs = append(d.RandomIDs, randomID)
	}
	return deliveries, rows.Err()
}

func CompleteDelivery(db *sql.DB, d Delivery) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	msg := d.Messages[0]
	_, err = tx.Exec(`delete from pending_deliveries where `+sameBatch+` and destination = ?`,
		msg.ChatID, msg.GroupedID, singleID(msg), d.Destination)
	if err != nil {
		return err
	}
	if err := markForwarded(tx, msg); err != nil {
		return err
	}
	return tx.Commit()
}

func markForwarded(tx *sql.Tx, msg Message) error {
	single := singleID(msg)
	_, err := tx.Exec(`update messages set forwarded = 1 where `+members(msg)+`
		and not exists(select 1 from pending_deliveries where `+sameBatch+`)`,
		msg.ChatID, msg.GroupedID, single)
	return err
}
