package db

import (
	"database/sql"
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/go-faster/errors"
)

type ChannelState struct {
	Done           bool
	Oldest, Newest int
}

func ReadChannelState(db *sql.DB, channel int64) (ChannelState, error) {
	var s ChannelState
	err := db.QueryRow(`SELECT backfillDone,oldestMessageId,newestMessageId
 FROM channel_backfill_state WHERE destChannelId=?`, channel).Scan(&s.Done, &s.Oldest, &s.Newest)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	return s, err
}

type ChannelPost struct {
	ID                   int
	Group, PostedAt      int64
	Members              []int
	Body                 string
	WithPhoto            bool
	HeaderChat           int64
	HeaderMessage        int
	Views, Forwards      int
	Reactions            map[string]int
	UpdatedAt, NextCheck int64
}

type sourceLink struct {
	chat    int64
	message int
	method  string
}

func matchPost(tx *sql.Tx, channel int64, p ChannelPost, wide time.Duration) (sourceLink, error) {
	var src sourceLink
	// A replay must not reassign an already claimed source or change its provenance.
	err := tx.QueryRow(`SELECT sourceChatId,sourceMessageId,matchMethod FROM channel_posts
 WHERE destChannelId=?1 AND destMessageId=?2 AND sourceChatId!=0
 UNION ALL SELECT chatId,messageId,'live' FROM forwards WHERE destChannelId=?1 AND destMessageId=?2 LIMIT 1`, channel, p.ID).Scan(&src.chat, &src.message, &src.method)
	if !errors.Is(err, sql.ErrNoRows) {
		return src, err
	}
	if p.HeaderChat != 0 {
		src = sourceLink{p.HeaderChat, p.HeaderMessage, "fwd_header"}
		err := tx.QueryRow(`SELECT coalesce(min(id),?2) FROM messages WHERE chatId=?1 AND groupedId!=0
 AND groupedId=(SELECT groupedId FROM messages WHERE chatId=?1 AND id=?2)`, src.chat, src.message).Scan(&src.message)
		return src, err
	}
	return matchByTime(tx, channel, p, wide)
}

func matchByTime(tx *sql.Tx, channel int64, p ChannelPost, wide time.Duration) (sourceLink, error) {
	var src sourceLink
	window := wide + 24*time.Hour
	if p.Body != "" {
		window = max(window, 7*24*time.Hour)
	}

	// Use the date index first, then probe only unclaimed deliveries for
	// this destination. Captions need not be on the lowest album member.
	rows, err := tx.Query(`SELECT f.chatId,f.messageId,m.withPhoto,
 CASE WHEN m.groupedId=0 THEN 1 ELSE (SELECT count(*) FROM messages WHERE chatId=m.chatId AND groupedId=m.groupedId) END,
 CASE WHEN m.groupedId=0 THEN m.body ELSE coalesce((SELECT body FROM messages WHERE chatId=m.chatId AND groupedId=m.groupedId AND trim(body)!='' ORDER BY id LIMIT 1),'') END
 FROM messages m CROSS JOIN forwards f ON f.chatId=m.chatId AND f.messageId=m.id
 WHERE unixepoch(m.sentDate) BETWEEN ? AND ? AND f.destination='channel:'||? AND f.destMessageId=0
 ORDER BY unixepoch(m.sentDate) DESC`, p.PostedAt-int64(window/time.Second), p.PostedAt, channel)
	if err != nil {
		return src, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var match sourceLink
		var photo bool
		var size int
		var body string
		if err := rows.Scan(&match.chat, &match.message, &photo, &size, &body); err != nil {
			return src, err
		}
		if strings.TrimSpace(body) != p.Body {
			continue
		}
		if p.Body != "" {
			match.method = "body_time"
			return match, nil
		}
		if photo != p.WithPhoto || size != len(p.Members) {
			continue
		}
		if src.chat != 0 {
			return sourceLink{}, nil
		}
		match.method = "media_time"
		src = match
	}
	return src, rows.Err()
}

func saveChannelPost(tx *sql.Tx, channel int64, p ChannelPost, wide time.Duration) error {
	src, err := matchPost(tx, channel, p, wide)
	if err != nil {
		return err
	}
	if src.chat != 0 {
		_, err = tx.Exec(`UPDATE forwards SET destChannelId=?1,destMessageId=?2,forwardedAt=coalesce(forwardedAt,?3)
 WHERE chatId=?4 AND messageId=?5 AND (destChannelId=?1 OR destination='channel:'||?1) AND destMessageId IN (0,?2)`, channel, p.ID, p.PostedAt, src.chat, src.message)
		if err != nil {
			return err
		}
	}

	counts, err := json.Marshal(p.Reactions)
	if err != nil {
		return err
	}
	total := 0
	for _, n := range p.Reactions {
		total += n
	}

	_, err = tx.Exec(`INSERT INTO channel_posts(destChannelId,destMessageId,groupedId,postedAt,sourceChatId,sourceMessageId,
 matchMethod,views,forwardsCount,reactionsTotal,reactionsJson,reactionsUpdatedAt,nextCheckAt)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(destChannelId,destMessageId) DO UPDATE SET
 groupedId=excluded.groupedId,postedAt=excluded.postedAt,sourceChatId=excluded.sourceChatId,
 sourceMessageId=excluded.sourceMessageId,matchMethod=excluded.matchMethod,views=excluded.views,
 forwardsCount=excluded.forwardsCount,reactionsTotal=excluded.reactionsTotal,reactionsJson=excluded.reactionsJson,
 reactionsUpdatedAt=excluded.reactionsUpdatedAt,nextCheckAt=excluded.nextCheckAt`,
		channel, p.ID, p.Group, p.PostedAt, src.chat, src.message, src.method, p.Views, p.Forwards, total, string(counts), p.UpdatedAt, p.NextCheck)
	if err != nil {
		return err
	}
	return saveAlbumMembers(tx, channel, p.ID, p.Members)
}

func saveAlbumMembers(tx *sql.Tx, channel int64, canonical int, members []int) error {
	for _, id := range members {
		if id != canonical {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO channel_album_items VALUES(?,?,?)`, channel, canonical, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// A crash can replay a page but never skip posts or claim a source twice.
func SaveChannelPage(db *sql.DB, channel int64, posts []ChannelPost, deleted []int, wide time.Duration, state *ChannelState) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, p := range posts {
		if err := saveChannelPost(tx, channel, p, wide); err != nil {
			return errors.Errorf("save channel post %d: %w", p.ID, err)
		}
	}
	for _, id := range deleted {
		const retire = `UPDATE channel_posts SET nextCheckAt=? WHERE destChannelId=? AND destMessageId=?`
		if _, err := tx.Exec(retire, int64(math.MaxInt64), channel, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM channel_album_items WHERE destChannelId=? AND memberId=?`, channel, id); err != nil {
			return err
		}
	}
	if state != nil {
		_, err := tx.Exec(`INSERT OR REPLACE INTO channel_backfill_state
 (destChannelId,backfillDone,oldestMessageId,newestMessageId) VALUES(?,?,?,?)`,
			channel, state.Done, state.Oldest, state.Newest)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

type ChannelBatch struct {
	IDs    []int
	Parent map[int]int
}

// Include every known album member in the same RPC as the canonical ID.
func DueChannelMessages(db *sql.DB, channel int64, now time.Time) (ChannelBatch, error) {
	rows, err := db.Query(`SELECT destMessageId,(SELECT json_group_array(memberId) FROM channel_album_items a
 WHERE a.destChannelId=p.destChannelId AND a.destMessageId=p.destMessageId)
 FROM channel_posts p WHERE destChannelId=? AND nextCheckAt<=? ORDER BY nextCheckAt LIMIT 100`, channel, now.Unix())
	if err != nil {
		return ChannelBatch{}, err
	}
	defer func() { _ = rows.Close() }()
	batch := ChannelBatch{Parent: make(map[int]int)}
	for rows.Next() {
		var id int
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return ChannelBatch{}, err
		}
		var members []int
		if err := json.Unmarshal(raw, &members); err != nil {
			return ChannelBatch{}, err
		}
		if len(batch.IDs)+1+len(members) > 100 {
			break
		}
		batch.IDs = append(batch.IDs, id)
		batch.IDs = append(batch.IDs, members...)
		for _, member := range members {
			batch.Parent[member] = id
		}
	}
	return batch, rows.Err()
}
