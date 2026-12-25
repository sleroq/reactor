package main

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
	"github.com/sleroq/reactor/src/monitor"
	"go.uber.org/zap"
)

func serveStats(ctx context.Context, options Options, logger *zap.SugaredLogger) error {
	reader, err := db.OpenReadOnly("./reactor.db")
	if err != nil {
		return errors.Errorf("open snapshot database: %w", err)
	}
	defer func() { _ = reader.Close() }()

	server := &http.Server{
		Addr:              options.Env.StatsAddr,
		Handler:           statsHandler(reader, options, logger),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      120 * time.Second,
	}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return ctx.Err()
}

func statsHandler(reader *sql.DB, options Options, logger *zap.SugaredLogger) http.Handler {
	var dest int64
	if len(options.DestChannels) > 0 {
		if channel, ok := options.DestChannels[0].(*tg.InputPeerChannel); ok {
			dest = channel.ChannelID
		}
	}

	auth := []byte("Bearer " + options.Env.StatsKey)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/reactor", func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), auth) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		chat, ok := snapshotChat(options.ChatsToMonitor, r.URL.Query()["chatId"])
		if !ok {
			http.Error(w, "expected one watched chatId", http.StatusBadRequest)
			return
		}

		ctx := r.Context()
		tx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			logger.Errorw("begin snapshot", "error", err)
			http.Error(w, "snapshot unavailable", http.StatusInternalServerError)
			return
		}
		defer func() { _ = tx.Rollback() }()

		env := options.Env
		var meta string
		err = tx.QueryRowContext(ctx, snapshotMeta, chat, dest, channelMark,
			env.TargetForwardsPerDay, env.Thresholds.Text, env.Thresholds.Photo, env.Thresholds.Forward).Scan(&meta)
		if err != nil {
			logger.Errorw("read snapshot metadata", "error", err)
			http.Error(w, "snapshot unavailable", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := writeSnapshot(ctx, w, tx, chat, dest, meta, env.Classifier.APIKey != ""); err != nil {
			// Never append an error or footer to an incomplete stream.
			logger.Errorw("stream snapshot", "chat", chat, "error", err)
			panic(http.ErrAbortHandler)
		}
	})
	return mux
}

func snapshotChat(chats []tg.InputPeerChannel, ids []string) (int64, bool) {
	if len(ids) == 0 && len(chats) == 1 {
		return chats[0].ChannelID, true
	}
	if len(ids) != 1 {
		return 0, false
	}
	id, err := strconv.ParseInt(ids[0], 10, 64)
	id = bareChannelID(id)
	return id, err == nil && monitorsChannel(chats, id)
}

func writeSnapshot(ctx context.Context, w io.Writer, tx *sql.Tx, chat, dest int64, meta string, classifierEnabled bool) error {
	const header = `{"source":"reactor","version":1,"chatId":%d,"generatedAt":%q}` + "\n%s\n"
	if _, err := fmt.Fprintf(w, header, channelMark-chat, time.Now().UTC().Format(time.RFC3339), meta); err != nil {
		return err
	}
	posts, err := writeRecords(ctx, w, tx, snapshotPosts,
		chat, dest, channelMark, classifierEnabled, db.ClassifierLiveSinceKey)
	if err != nil {
		return errors.Errorf("posts: %w", err)
	}
	thresholds, err := writeRecords(ctx, w, tx, snapshotThresholds, chat)
	if err != nil {
		return errors.Errorf("thresholds: %w", err)
	}
	voterDays, err := writeVoterDays(ctx, w, tx, chat)
	if err != nil {
		return errors.Errorf("voter days: %w", err)
	}
	_, err = fmt.Fprintf(w, `{"count":%d}`+"\n", 1+posts+thresholds+voterDays)
	return err
}

func writeVoterDays(ctx context.Context, w io.Writer, tx *sql.Tx, chat int64) (int, error) {
	days, err := monitor.VoterDays(ctx, tx, chat)
	if err != nil {
		return 0, err
	}
	enc := json.NewEncoder(w)
	for _, day := range days {
		record := struct {
			Type string `json:"type"`
			*monitor.VoterDay
		}{"voter_day", day}
		if err := enc.Encode(record); err != nil {
			return 0, err
		}
	}
	return len(days), nil
}

func writeRecords(ctx context.Context, w io.Writer, tx *sql.Tx, query string, args ...any) (int, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var count int
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return 0, err
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
			return 0, err
		}
		count++
	}
	return count, rows.Err()
}

const snapshotMeta = `
SELECT json_object(
 'type','meta',
 'coverageFrom',(SELECT strftime('%Y-%m-%dT%H:%M:%SZ',min(sentDate)) FROM messages WHERE chatId=?1),
 'destChannelId',?3-nullif(?2,0),
 'destChannelUsername',(SELECT nullif(json_extract(CAST(body AS TEXT),'$.Username'),'') FROM chats WHERE id=?2),
 'targetForwardsPerDay',?4,
 'thresholds',json_object('text',coalesce(textThreshold,?5),'photo',coalesce(photoThreshold,?6),'forward',coalesce(forwardThreshold,?7)))
FROM (SELECT 1) LEFT JOIN (SELECT * FROM threshold_history WHERE chatId=?1 ORDER BY recordedAt DESC LIMIT 1) ON true`

// Held posts can reference any album member. All other source keys are canonical.
// Select one delivery and one channel post per key, preferring the primary channel.
const snapshotPosts = `
WITH candidates AS (
 SELECT DISTINCT CASE WHEN m.groupedId!=0 THEN
   (SELECT min(id) FROM messages WHERE chatId=?1 AND groupedId=m.groupedId) ELSE m.id END AS messageId
 FROM rating_queue q JOIN live_messages m ON m.chatId=q.chatId AND m.id=q.messageId
 JOIN history_head h ON h.chatId=m.chatId
 WHERE q.chatId=?1 AND NOT m.forwarded AND unixepoch(m.sentDate)>=h.reviewBefore
 AND (m.groupedId=0 OR NOT EXISTS (
   SELECT 1 FROM messages a WHERE a.chatId=?1 AND a.groupedId=m.groupedId AND a.forwarded))
 AND (NOT ?4 OR unixepoch(m.sentDate)>=(SELECT CAST(value AS INTEGER) FROM backfill_meta WHERE key=?5))
 AND NOT EXISTS (SELECT 1 FROM pending_deliveries d WHERE d.chatId=?1 AND d.groupedId=m.groupedId
   AND d.singleId=CASE WHEN m.groupedId!=0 THEN 0 ELSE m.id END)
), held AS (
 SELECT coalesce((SELECT min(id) FROM messages WHERE chatId=?1 AND groupedId=m.groupedId AND groupedId!=0), h.messageId) AS messageId,
        max(h.rating) AS rating
 FROM held_posts h LEFT JOIN messages m ON m.chatId=?1 AND m.id=h.messageId
 WHERE h.chatId=?1 GROUP BY 1
), ids AS (
 SELECT messageId FROM held
 UNION SELECT messageId FROM forwards WHERE chatId=?1
 UNION SELECT messageId FROM message_ratings WHERE chatId=?1
)
SELECT json_object(
 'type','post','messageId',i.messageId,
 'groupedId',CAST(nullif(coalesce(f.groupedId,r.groupedId,m.groupedId),0) AS TEXT),
 'category',coalesce(f.category,r.category,CASE WHEN m.fwdFromUser!=0 OR m.fwdFromChannel!=0 THEN 'forward' WHEN m.withPhoto THEN 'photo' ELSE 'text' END),
 'status',CASE WHEN f.messageId IS NOT NULL THEN 'forwarded' WHEN h.messageId IS NOT NULL THEN 'held' ELSE 'evaluated' END,
 'score',coalesce(f.score,r.lastScore,h.rating,0),'peakScore',coalesce(r.peakScore,f.score,h.rating,0),
 'threshold',coalesce(f.threshold,r.lastThreshold),
 'decisionRepliesBonus',CASE WHEN f.messageId IS NOT NULL THEN s.decisionRepliesBonus END,
 'lastScore',r.lastScore,'evaluatedAt',strftime('%Y-%m-%dT%H:%M:%SZ',r.evaluatedAt,'unixepoch'),
 'canStillForward',json(CASE WHEN f.messageId IS NULL AND h.messageId IS NULL
   AND i.messageId IN (SELECT messageId FROM candidates) THEN 'true' ELSE 'false' END),
 'closerId',CASE WHEN f.messageId IS NOT NULL THEN s.closerId END,'scoutIds',json(s.scoutIds),
 'reactionsPos',coalesce(r.reactionsPos,0),'reactionsNeg',coalesce(r.reactionsNeg,0),
 'critiqueNeg',coalesce(r.critiqueNeg,0),'sympathyNeg',coalesce(r.sympathyNeg,0),'paidStars',coalesce(r.paidStars,0),
 'positiveReplies',coalesce(r.positiveReplies,0),'negativeReplies',coalesce(r.negativeReplies,0),
 'repliesPos',coalesce(r.repliesPos,0),'repliesNeg',coalesce(r.repliesNeg,0),'repliesBonus',coalesce(r.repliesBonus,0),
 'stopWordPenalty',coalesce(r.stopWordPenalty,0),
 'thresholdReachedAt',CASE WHEN f.messageId IS NOT NULL THEN strftime('%Y-%m-%dT%H:%M:%SZ',s.thresholdReachedAt,'unixepoch') END,
 'forwardedAt',strftime('%Y-%m-%dT%H:%M:%SZ',f.forwardedAt,'unixepoch'),
 'noQuote',json(CASE f.noQuote WHEN 1 THEN 'true' WHEN 0 THEN 'false' END),
 'destChannelId',?3-coalesce(c.destChannelId,nullif(f.destChannelId,0)),
 'destMessageId',coalesce(c.destMessageId,nullif(f.destMessageId,0)),
 'channelReactions',c.reactionsTotal,'channelReactionsByEmoji',json(c.reactionsJson),
 'channelViews',c.views,'channelForwards',c.forwardsCount,
 'channelPostedAt',strftime('%Y-%m-%dT%H:%M:%SZ',c.postedAt,'unixepoch'))
FROM ids i
LEFT JOIN held h ON h.messageId=i.messageId
LEFT JOIN messages m ON m.chatId=?1 AND m.id=i.messageId
LEFT JOIN message_ratings r ON r.chatId=?1 AND r.messageId=i.messageId
LEFT JOIN post_support s ON s.chatId=?1 AND s.groupedId=coalesce(m.groupedId,0)
 AND s.singleId=CASE WHEN m.groupedId!=0 THEN 0 ELSE i.messageId END
LEFT JOIN forwards f ON f.rowid=(
 SELECT rowid FROM forwards WHERE chatId=?1 AND messageId=i.messageId
 ORDER BY destChannelId=?2 DESC, destination LIMIT 1)
LEFT JOIN channel_posts c ON c.rowid=coalesce(
 (SELECT rowid FROM channel_posts WHERE destChannelId=f.destChannelId AND destMessageId=f.destMessageId),
 (SELECT rowid FROM channel_posts WHERE sourceChatId=?1 AND sourceMessageId=i.messageId
  AND (coalesce(f.destChannelId,0)=0 OR destChannelId=f.destChannelId)
  ORDER BY destChannelId=?2 DESC,destChannelId,destMessageId LIMIT 1))
ORDER BY i.messageId`

const snapshotThresholds = `
SELECT json_object('type','threshold','recordedAt',strftime('%Y-%m-%dT%H:%M:%SZ',recordedAt,'unixepoch'),
 'text',textThreshold,'photo',photoThreshold,'forward',forwardThreshold,'samples',sampleCount,
 'estimated',json(CASE WHEN estimated THEN 'true' ELSE 'false' END))
FROM threshold_history WHERE chatId=?1 ORDER BY recordedAt`
