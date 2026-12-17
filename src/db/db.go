package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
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
		return Message{}, errors.Wrap(err, "identifying message sender")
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
		return Message{}, errors.Wrap(err, "starting message save")
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.Exec(`
		insert into messages (
			id, sentDate, chatId, replyTo, fwdFromUser, fwdFromChannel,
			withPhoto, userId, body, groupedId
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		on conflict(id, chatId) do update set userId = excluded.userId
		where messages.userId = 0`,
		message.ID, message.SentDate, message.ChatID, message.ReplyTo,
		message.FwdFromUser, message.FwdFromChannel, message.WithPhoto,
		message.UserID, message.Body, message.GroupedID)
	if err != nil {
		return Message{}, errors.Wrap(err, "saving message to database")
	}

	// Only new or repaired messages need a rating pass, not unchanged replays.
	_, err = tx.Exec(`insert or ignore into rating_queue(chatId, messageId)
		select ?, ? where changes() > 0`, chatID, msg.ID)
	if err != nil {
		return Message{}, errors.Wrap(err, "queueing message for rating")
	}
	if err := tx.Commit(); err != nil {
		return Message{}, errors.Wrap(err, "committing message save")
	}

	return message, nil
}

func UpdateMessageBody(db *sql.DB, msg Message) error {
	_, err := db.Exec(`
		update messages
		set body = :body
		where id = :id
		and chatId = :chatID
	`, msg.Body, msg.ID, msg.ChatID)

	if err != nil {
		return errors.Wrap(err, "updating message body")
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
		insert into reactions (
            chatId,
			messageId,
			userId,
			emoticon,
			documentId,
			sentDate,
			flags,
			big
		) values (
		    :chatID,
		    :messageID,
		    :userID,
			:emoticon,
		    :documentID,
			:sentDate,
			:flags,
			:big
		)`,
		reaction.ChatID,
		reaction.MessageID,
		reaction.UserID,
		reaction.Emoticon,
		reaction.DocumentID,
		reaction.SentDate,
		reaction.Flags,
		reaction.Big,
	)

	if err != nil {
		return errors.Wrap(err, "inserting new reaction")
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
	defer func() { _ = rows.Close() }()

	var messages []Message
	for rows.Next() {
		var message Message
		err := rows.Scan(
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
		)
		if err != nil {
			return nil, errors.Wrap(err, "scanning message row")
		}

		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Wrap(err, "iterating message rows")
	}

	return messages, nil
}

func GetMessage(db *sql.DB, chatID int64, msgID int) (Message, error) {
	msgRows, err := db.Query(`
		select *
		from messages
		where id = :messageID
			and chatId = :chatID
	`, msgID, chatID)
	if err != nil {
		return Message{}, errors.Wrap(err, "getting message replies")
	}

	messages, err := ScanMessageRows(msgRows)
	if err != nil {
		return Message{}, errors.Wrap(err, "scanning message rows")
	}

	if len(messages) > 0 {
		return messages[0], nil
	}

	return Message{}, sql.ErrNoRows
}

func GetReplies(db *sql.DB, chatID int64, replyTo int) ([]Message, error) {
	msgRows, err := db.Query(`
		select *
		from messages
		where replyTo = :messageID
			and chatId = :chatID
	`, replyTo, chatID)
	if err != nil {
		return nil, errors.Wrap(err, "getting message replies")
	}

	return ScanMessageRows(msgRows)
}

func GetMessagesBetween(db *sql.DB, chatID int64, start, end time.Time) ([]Message, error) {
	msgRows, err := db.Query(`
		select * from messages
		where sentDate >= :startDate
			and sentDate <= :endDate
			and chatId = :chatID
	`, start, end, chatID)
	if err != nil {
		return nil, errors.Wrap(err, "getting messages in date range")
	}

	return ScanMessageRows(msgRows)
}

func GetReactionsForMessagesBetween(db *sql.DB, chatID int64, start, end time.Time) ([]Reaction, error) {
	rows, err := db.Query(`
		select
			r.chatId,
			r.messageId,
			r.userId,
			r.emoticon,
			r.documentId,
			r.sentDate,
			r.flags,
			r.big
		from reactions r
		join messages m on m.id = r.messageId and m.chatId = r.chatId
		where m.chatId = :chatID
			and m.sentDate >= :startDate
			and m.sentDate <= :endDate
	`, chatID, start, end)
	if err != nil {
		return nil, errors.Wrap(err, "querying reactions in message date range")
	}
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
			return nil, errors.Wrap(err, "scanning reaction in message date range")
		}
		reactions = append(reactions, reaction)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Wrap(err, "iterating reactions in message date range")
	}
	return reactions, nil
}

func GetRepliesForMessagesBetween(db *sql.DB, chatID int64, start, end time.Time) ([]Message, error) {
	rows, err := db.Query(`
		select reply.*
		from messages reply
		join messages parent on parent.id = reply.replyTo and parent.chatId = reply.chatId
		where parent.chatId = :chatID
			and parent.sentDate >= :startDate
			and parent.sentDate <= :endDate
	`, chatID, start, end)
	if err != nil {
		return nil, errors.Wrap(err, "getting replies in parent message date range")
	}
	return ScanMessageRows(rows)
}

func GetSavedReactions(db *sql.DB, chatID int64, messageID int) ([]Reaction, error) {
	rows, err := db.Query(`
		select
		    chatId,
			messageId,
			userId,
			emoticon,
			documentId,
			sentDate,
			flags,
			big
		from reactions
		where chatId = :chatID
		    and messageId = :messageID
	`, chatID, messageID)
	if err != nil {
		return nil, errors.Wrap(err, "querying reactions for message")
	}
	defer func() { _ = rows.Close() }()

	var reactions []Reaction
	for rows.Next() {
		var reaction Reaction
		err = rows.Scan(
			&reaction.ChatID,
			&reaction.MessageID,
			&reaction.UserID,
			&reaction.Emoticon,
			&reaction.DocumentID,
			&reaction.SentDate,
			&reaction.Flags,
			&reaction.Big,
		)
		if err != nil {
			return nil, errors.Wrap(err, "scanning result")
		}

		reactions = append(reactions, reaction)
	}

	err = rows.Err()
	if err != nil {
		return nil, errors.Wrap(err, "querying reactions row for a message")
	}

	return reactions, nil
}

func SaveChat(channel *tg.Channel, db *sql.DB) error {
	body, err := json.Marshal(channel)
	if err != nil {
		return errors.Wrap(err, "marshalling chat data")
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
		return errors.Wrap(err, "saving chat to database")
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
	db, err := sql.Open("sqlite3", "./reactor.db")
	if err != nil {
		return nil, errors.Wrap(err, "opening sqlite database")
	}

	defer func() {
		if err != nil {
			_ = db.Close()
		}
	}()
	db.SetMaxOpenConns(1)

	_, err = db.Exec(`
		create table if not exists chats (
			id integer not null primary key,
			updatedAt datetime default (datetime('now')),
			createdAt datetime default (datetime('now')),
			accessHash integer not null,
			body text
		);
	`)
	if err != nil {
		return nil, errors.Wrap(err, "creating chats table")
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
	`)
	if err != nil {
		return nil, errors.Wrap(err, "creating messages table")
	}
	_, err = db.Exec(`
		create index if not exists messages_chat_sent_date
		on messages(chatId, sentDate);
	`)
	if err != nil {
		return nil, errors.Wrap(err, "creating messages history index")
	}

	_, err = db.Exec(`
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
	`)
	if err != nil {
		return nil, errors.Wrap(err, "creating reactions table")
	}
	_, err = db.Exec(`
		create index if not exists reactions_chat_message
		on reactions(chatId, messageId);
	`)
	if err != nil {
		return nil, errors.Wrap(err, "creating reactions message index")
	}

	if err = setupWork(db); err != nil {
		return nil, errors.Wrap(err, "creating monitor tables")
	}
	if err = SetupDeliveries(db); err != nil {
		return nil, errors.Wrap(err, "creating delivery tables")
	}
	return db, nil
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
		return errors.Wrap(err, "starting reaction sync")
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec(`delete from reactions where chatId = ? and messageId = ?`, target.ChatID, target.MessageID)
	if err != nil {
		return errors.Wrap(err, "clearing previous reactions")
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
		return nil, errors.Wrap(err, "querying chats")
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
			return nil, errors.Wrap(err, "scanning result")
		}

		err = json.Unmarshal([]byte(body), &chat.Body)
		if err != nil {
			return nil, errors.Wrap(err, "unmarshalling result")
		}

		chats = append(chats, chat)
	}

	if err := chatRows.Err(); err != nil {
		return nil, errors.Wrap(err, "iterating chats")
	}

	return chats, nil
}
