package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	_ "github.com/mattn/go-sqlite3"
)

var ErrMessageGone = errors.New("telegram message no longer exists")

func SignedPeerID(peer tg.PeerClass) (int64, error) {
	switch p := peer.(type) {
	case *tg.PeerUser:
		return p.UserID, nil
	case *tg.PeerChannel:
		return -p.ChannelID, nil
	case *tg.PeerChat:
		return -p.ChatID, nil
	default:
		return 0, fmt.Errorf("unexpected peer type: %T", peer)
	}
}

func telegramMessage(msg *tg.Message, chatID int64) (Message, error) {
	sentDate := time.Unix(int64(msg.Date), 0)

	sender := msg.FromID
	if sender == nil {
		sender = &tg.PeerChannel{ChannelID: chatID}
	}
	userID, err := SignedPeerID(sender)
	if err != nil {
		return Message{}, errors.Errorf("identifying message sender: %w", err)
	}

	var fwdFromUser int64
	var fwdFromChannel int64

	switch v := msg.FwdFrom.FromID.(type) {
	case *tg.PeerUser:
		fwdFromUser = v.UserID
	case *tg.PeerChannel:
		fwdFromChannel = v.ChannelID
	case *tg.PeerChat, nil:
	default:
		return Message{}, fmt.Errorf("unexpected forward peer sender type %s", v)
	}

	hasPhoto := false
	switch msg.Media.(type) {
	case *tg.MessageMediaPhoto, *tg.MessageMediaStory:
		hasPhoto = true
	}

	replyID, err := replyMessageID(msg.ReplyTo)
	if err != nil {
		return Message{}, err
	}

	return Message{
		ID:             msg.ID,
		UpdatedAt:      time.Now(),
		SentDate:       sentDate,
		ChatID:         chatID,
		Forwarded:      false,
		FwdFromUser:    fwdFromUser,
		FwdFromChannel: fwdFromChannel,
		WithPhoto:      hasPhoto,
		ReplyTo:        replyID,
		UserID:         userID,
		Body:           msg.Message,
		GroupedID:      msg.GroupedID,
	}, nil
}

func replyMessageID(reply tg.MessageReplyHeaderClass) (int, error) {
	switch v := reply.(type) {
	case *tg.MessageReplyHeader:
		return v.ReplyToMsgID, nil
	case *tg.MessageReplyStoryHeader, nil:
		// Story IDs are not message IDs, so they cannot be represented by replyTo.
		return 0, nil
	default:
		return 0, fmt.Errorf("unexpected reply type: %T", v)
	}
}

func SaveMessage(msg *tg.Message, chatID int64, db *sql.DB) (Message, error) {
	message, err := telegramMessage(msg, chatID)
	if err != nil {
		return Message{}, err
	}

	tx, err := db.Begin()
	if err != nil {
		return Message{}, errors.Errorf("starting message save: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.Exec(`
		insert into messages (
			id, sentDate, chatId, replyTo, fwdFromUser, fwdFromChannel,
			withPhoto, userId, body, groupedId
		) select ?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10
		where not exists (select 1 from deleted_messages where chatId=?3 and messageId=?1)
		on conflict(id, chatId) do update set userId = excluded.userId
		where messages.userId = 0`,
		message.ID, message.SentDate, message.ChatID, message.ReplyTo,
		message.FwdFromUser, message.FwdFromChannel, message.WithPhoto,
		message.UserID, message.Body, message.GroupedID)
	if err != nil {
		return Message{}, errors.Errorf("saving message to database: %w", err)
	}

	// Only new or repaired messages need work, not unchanged or deleted replays.
	changed, err := result.RowsAffected()
	if err != nil {
		return Message{}, err
	}
	if changed == 0 {
		return message, nil
	}
	_, err = tx.Exec(`insert or ignore into rating_queue(chatId, messageId) values (?, ?)`, chatID, msg.ID)
	if err != nil {
		return Message{}, errors.Errorf("queueing message for rating: %w", err)
	}
	if message.GroupedID != 0 {
		if err := rekeyAlbum(tx, message); err != nil {
			return Message{}, errors.Errorf("updating album stats: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return Message{}, errors.Errorf("committing message save: %w", err)
	}

	return message, nil
}

func UpdateMessageBody(db *sql.DB, msg Message) error {
	_, err := db.Exec(`
		update messages
		set body = :body, updatedAt = datetime('now')
		where id = :id and chatId = :chatID and body != :body
		and not exists (select 1 from deleted_messages where chatId = :chatID and messageId = :id)
	`, msg.Body, msg.ID, msg.ChatID)

	if err != nil {
		return errors.Errorf("updating message body: %w", err)
	}

	return nil
}

func SaveReaction(db *sql.DB, reaction Reaction) error {
	return insertReaction(db, reaction)
}

func insertReaction(db interface {
	Exec(string, ...any) (sql.Result, error)
}, reaction Reaction) error {
	_, err := db.Exec(`
		insert into reactions (chatId, messageId, userId, emoticon, documentId, sentDate, flags, big)
 values (?, ?, ?, ?, ?, ?, ?, ?)`,
		reaction.ChatID, reaction.MessageID, reaction.UserID, reaction.Emoticon, reaction.DocumentID,
		reaction.SentDate, reaction.Flags, reaction.Big,
	)

	if err != nil {
		return errors.Errorf("inserting new reaction: %w", err)
	}

	return nil
}

func UpdateForwarded(db *sql.DB, chatID int64, messageID int) error {
	_, err := db.Exec(`
		update messages
		set forwarded = 1
		where chatId = :chatID
			and id = :messageID
	`, chatID, messageID)

	return err
}

func ScanMessageRows(rows *sql.Rows) ([]Message, error) {
	return scanMessageRows(rows, false)
}

func scanMessageRows(rows *sql.Rows, queued bool) ([]Message, error) {
	defer func() { _ = rows.Close() }()

	var messages []Message
	for rows.Next() {
		var message Message
		fields := []any{
			&message.ID,
			&message.UpdatedAt,
			&message.SentDate,
			&message.ChatID,
			&message.Forwarded,
			&message.FwdFromUser,
			&message.FwdFromChannel,
			&message.WithPhoto,
			&message.ReplyTo,
			&message.UserID,
			&message.Body,
			&message.GroupedID,
		}
		if queued {
			fields = append(fields, &message.ratingJob, &message.HasRating)
		}
		if err := rows.Scan(fields...); err != nil {
			return nil, errors.Errorf("scanning message row: %w", err)
		}

		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Errorf("iterating message rows: %w", err)
	}

	return messages, nil
}

func GetMessage(db *sql.DB, chatID int64, msgID int) (Message, error) {
	msgRows, err := db.Query(`
		select *
		from live_messages
		where id = :messageID
			and chatId = :chatID
	`, msgID, chatID)
	if err != nil {
		return Message{}, errors.Errorf("getting message replies: %w", err)
	}

	messages, err := ScanMessageRows(msgRows)
	if err != nil {
		return Message{}, errors.Errorf("scanning message rows: %w", err)
	}

	if len(messages) > 0 {
		return messages[0], nil
	}

	return Message{}, sql.ErrNoRows
}

func GetReplies(db *sql.DB, chatID int64, replyTo int) ([]Message, error) {
	msgRows, err := db.Query(`
		select *
		from live_messages
		where replyTo = :messageID
			and chatId = :chatID
	`, replyTo, chatID)
	if err != nil {
		return nil, errors.Errorf("getting message replies: %w", err)
	}

	return ScanMessageRows(msgRows)
}

// A single JSON parameter avoids SQLite's bind limit for large sets of parent IDs.
func queryMessageIDs(db *sql.DB, query string, chatID int64, ids []int) (*sql.Rows, error) {
	batch, err := json.Marshal(ids)
	if err != nil {
		return nil, errors.Errorf("encoding message IDs: %w", err)
	}
	return db.Query(query, chatID, string(batch))
}

func GetMessagesByIDs(database *sql.DB, chatID int64, ids []int) ([]Message, error) {
	const query = `SELECT * FROM live_messages WHERE chatId=? AND id IN (SELECT value FROM json_each(?)) ORDER BY id`
	rows, err := queryMessageIDs(database, query, chatID, ids)
	if err != nil {
		return nil, errors.Errorf("querying messages by ID: %w", err)
	}
	return ScanMessageRows(rows)
}

func GetRepliesForParents(database *sql.DB, chatID int64, parentIDs []int) ([]Message, error) {
	const query = `SELECT * FROM live_messages WHERE chatId=? AND replyTo IN (SELECT value FROM json_each(?))`
	rows, err := queryMessageIDs(database, query, chatID, parentIDs)
	if err != nil {
		return nil, errors.Errorf("querying replies for parents: %w", err)
	}
	return ScanMessageRows(rows)
}

func GetMessagesBetween(db *sql.DB, chatID int64, start, end time.Time) ([]Message, error) {
	msgRows, err := db.Query(`
		select * from live_messages
		where sentDate >= :startDate
			and sentDate <= :endDate
			and chatId = :chatID
	`, start, end, chatID)
	if err != nil {
		return nil, errors.Errorf("getting messages in date range: %w", err)
	}

	return ScanMessageRows(msgRows)
}

// Older databases stored paid reactions as plain stars. Keep custom emoji with a star fallback.
const sourceReaction = `(r.emoticon IS NOT '⭐' OR r.documentId != 0)`

const selectReactions = `SELECT r.chatId, r.messageId, r.userId, coalesce(r.emoticon,''), coalesce(r.documentId,0),
 r.sentDate, r.flags, r.big FROM reactions r `

func GetReactionsForMessagesBetween(db *sql.DB, chatID int64, start, end time.Time) ([]Reaction, error) {
	rows, err := db.Query(selectReactions+`
		join live_messages m on m.id = r.messageId and m.chatId = r.chatId
		where m.chatId = :chatID
			and m.sentDate >= :startDate
			and m.sentDate <= :endDate
			and `+sourceReaction+`
	`, chatID, start, end)
	if err != nil {
		return nil, errors.Errorf("querying reactions in message date range: %w", err)
	}
	return scanReactions(rows)
}

func GetReactionsForParents(database *sql.DB, chatID int64, parentIDs []int) ([]Reaction, error) {
	const query = selectReactions + `WHERE r.chatId=? AND r.messageId IN (SELECT value FROM json_each(?)) AND ` + sourceReaction
	rows, err := queryMessageIDs(database, query, chatID, parentIDs)
	if err != nil {
		return nil, errors.Errorf("querying reactions for parents: %w", err)
	}
	return scanReactions(rows)
}

func scanReactions(rows *sql.Rows) ([]Reaction, error) {
	defer func() { _ = rows.Close() }()

	var reactions []Reaction
	for rows.Next() {
		var reaction Reaction
		if err := rows.Scan(
			&reaction.ChatID,
			&reaction.MessageID,
			&reaction.UserID,
			&reaction.Emoticon,
			&reaction.DocumentID,
			&reaction.SentDate,
			&reaction.Flags,
			&reaction.Big,
		); err != nil {
			return nil, errors.Errorf("scanning reaction in message date range: %w", err)
		}
		reactions = append(reactions, reaction)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Errorf("iterating reactions in message date range: %w", err)
	}
	return reactions, nil
}

func GetRepliesForMessagesBetween(db *sql.DB, chatID int64, start, end time.Time) ([]Message, error) {
	rows, err := db.Query(`
		select reply.*
		from live_messages reply
		join live_messages parent on parent.id = reply.replyTo and parent.chatId = reply.chatId
		where parent.chatId = :chatID
			and parent.sentDate >= :startDate
			and parent.sentDate <= :endDate
	`, chatID, start, end)
	if err != nil {
		return nil, errors.Errorf("getting replies in parent message date range: %w", err)
	}
	return ScanMessageRows(rows)
}

func GetSavedReactions(db *sql.DB, chatID int64, messageID int) ([]Reaction, error) {
	rows, err := db.Query(selectReactions+`
		where chatId = :chatID
		    and messageId = :messageID and `+sourceReaction+`
	`, chatID, messageID)
	if err != nil {
		return nil, errors.Errorf("querying reactions for message: %w", err)
	}
	return scanReactions(rows)
}

func SaveChat(channel *tg.Channel, db *sql.DB) error {
	body, err := json.Marshal(channel)
	if err != nil {
		return errors.Errorf("marshalling chat data: %w", err)
	}

	_, err = db.Exec(`
		insert into chats (
			id,
			accessHash,
			body
		) values (
			:ID,
			:accessHash,
			:body
		) on conflict(id) do update set
			accessHash = excluded.accessHash,
			body = excluded.body,
			updatedAt = datetime('now')
	`, channel.ID, channel.AccessHash, body)
	if err != nil {
		return errors.Errorf("saving chat to database: %w", err)
	}

	return nil
}

type Chat struct {
	ID         int64
	AccessHash int64
	UpdatedAt  time.Time
	CreatedAt  time.Time
	Body       map[string]any
}

type Message struct {
	ID             int
	UpdatedAt      time.Time
	SentDate       time.Time
	ChatID         int64
	Forwarded      bool
	FwdFromUser    int64
	FwdFromChannel int64
	WithPhoto      bool
	ReplyTo        int
	UserID         int64
	Body           string
	GroupedID      int64

	// Populated only by DueRatings.
	ratingJob int64
	HasRating bool
}

type Reaction struct {
	ChatID     int64
	MessageID  int
	UserID     int64
	Emoticon   string
	DocumentID int64
	SentDate   time.Time
	Flags      bin.Fields
	Big        bool
}

func SetupDB() (*sql.DB, error) {
	return SetupDBAt("./reactor.db")
}

// Connection-local pragmas must be applied on every connection, including
// replacements opened by database/sql after cancellation.
func openSQLite(path, options string) (*sql.DB, error) {
	if path != ":memory:" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		path = (&url.URL{Scheme: "file", Path: abs}).String()
	}
	return sql.Open("sqlite3", path+"?_busy_timeout=5000&"+options)
}

func OpenReadOnly(path string) (*sql.DB, error) {
	db, err := openSQLite(path, "mode=ro&_query_only=on")
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, errors.Errorf("opening read-only database: %w", err)
	}
	return db, nil
}

func SetupDBAt(path string) (*sql.DB, error) {
	db, err := openSQLite(path, "_journal_mode=WAL&_synchronous=NORMAL")
	if err != nil {
		return nil, errors.Errorf("opening sqlite database: %w", err)
	}

	db.SetMaxOpenConns(1)
	if err := setupSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func setupSchema(db *sql.DB) error {
	_, err := db.Exec(`
		create table if not exists chats (
			id integer not null primary key,
			updatedAt datetime default (datetime('now')),
			createdAt datetime default (datetime('now')),
			accessHash integer not null,
			body text
		);
	`)
	if err != nil {
		return errors.Errorf("creating chats table: %w", err)
	}

	_, err = db.Exec(`
		create table if not exists messages (
			id integer not null,
			updatedAt datetime default (datetime('now')),
			sentDate timestamp not null,
			chatId integer not null,
			forwarded integer default 0,
			fwdFromUser integer default 0,
			fwdFromChannel integer default 0,
			withPhoto integer not null,
			replyTo integer default 0,
			userId integer not null,
			body text not null,
			groupedId integer default 0,
			primary key (id, chatId),
			foreign key(chatId) references chats(id)
		);
		create index if not exists messages_chat_sent_date
		on messages(chatId, sentDate);
	`)
	if err != nil {
		return errors.Errorf("creating messages table and index: %w", err)
	}

	if err := setupReactions(db); err != nil {
		return err
	}
	if err := setupWork(db); err != nil {
		return errors.Errorf("creating monitor tables: %w", err)
	}
	if err := SetupDeliveries(db); err != nil {
		return errors.Errorf("creating delivery tables: %w", err)
	}
	if err := setupStats(db); err != nil {
		return errors.Errorf("creating stats tables: %w", err)
	}
	if err := setupScores(db); err != nil {
		return errors.Errorf("creating score tables: %w", err)
	}
	if err := setupIgnoredUsers(db); err != nil {
		return errors.Errorf("setting up ignored users: %w", err)
	}
	return setupDeletions(db)
}

func runBackfillOnce(db *sql.DB, key string, apply func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return errors.Errorf("starting %s: %w", key, err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(`INSERT INTO backfill_meta(key,value) VALUES(?,'done') ON CONFLICT(key) DO NOTHING`, key)
	if err != nil {
		return errors.Errorf("marking %s: %w", key, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return errors.Errorf("checking %s: %w", key, err)
	}
	if n == 0 {
		return nil
	}
	if err := apply(tx); err != nil {
		return errors.Errorf("applying %s: %w", key, err)
	}
	if err := tx.Commit(); err != nil {
		return errors.Errorf("committing %s: %w", key, err)
	}
	return nil
}

func setupReactions(db *sql.DB) error {
	_, err := db.Exec(`
		create table if not exists reactions (
			messageId integer not null,
			chatId integer not null,
			userId integer not null,
			emoticon text,
			documentId integer,
			sentDate datetime not null,
			flags integer not null,
			big integer not null,
			foreign key(messageId, chatId) references messages(id, chatId)
		);
		create index if not exists reactions_chat_message
		on reactions(chatId, messageId);
	`)
	if err != nil {
		return errors.Errorf("creating reactions table and index: %w", err)
	}
	return nil
}

func SyncPeerReactions(botdb *sql.DB, old, new []Reaction) (err error) {
	if len(old) == 0 && len(new) == 0 {
		return nil
	}
	target, err := reactionTarget(old, new)
	if err != nil {
		return err
	}

	tx, err := botdb.Begin()
	if err != nil {
		return errors.Errorf("starting reaction sync: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec(`delete from reactions where chatId = ? and messageId = ?`, target.ChatID, target.MessageID)
	if err != nil {
		return errors.Errorf("clearing previous reactions: %w", err)
	}
	for _, reaction := range new {
		if err := insertReaction(tx, reaction); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func reactionTarget(old, new []Reaction) (Reaction, error) {
	var target Reaction
	if len(old) > 0 {
		target = old[0]
	} else {
		target = new[0]
	}
	for _, snapshot := range [][]Reaction{old, new} {
		for _, r := range snapshot {
			if r.ChatID != target.ChatID || r.MessageID != target.MessageID {
				return Reaction{}, errors.New("reaction snapshot spans multiple messages")
			}
		}
	}

	return target, nil
}

func GetOnlySavedChats(sources []tg.InputPeerChannel, db *sql.DB) ([]Chat, error) {
	var IDs []string

	for _, source := range sources {
		IDs = append(IDs, strconv.FormatInt(source.ChannelID, 10))
	}

	if len(IDs) == 0 {
		return []Chat{}, nil
	}

	query := fmt.Sprintf(`
		select * from chats
		where id in (%s)
	`, strings.Join(IDs, ", "))

	chatRows, err := db.Query(query)
	if err != nil {
		return nil, errors.Errorf("querying chats: %w", err)
	}
	defer func() {
		_ = chatRows.Close()
	}()

	var chats []Chat
	for chatRows.Next() {
		var chat Chat
		var body string
		err = chatRows.Scan(
			&chat.ID,
			&chat.UpdatedAt,
			&chat.CreatedAt,
			&chat.AccessHash,
			&body,
		)
		if err != nil {
			return nil, errors.Errorf("scanning result: %w", err)
		}

		err = json.Unmarshal([]byte(body), &chat.Body)
		if err != nil {
			return nil, errors.Errorf("unmarshalling result: %w", err)
		}

		chats = append(chats, chat)
	}

	if err := chatRows.Err(); err != nil {
		return nil, errors.Errorf("iterating chats: %w", err)
	}

	return chats, nil
}
