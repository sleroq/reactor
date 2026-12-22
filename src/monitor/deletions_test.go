package monitor

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

type deletionClient struct{ historyClient }

func (*deletionClient) GetMessagesReactions(context.Context, db.Chat, []db.Message) ([]*tg.UpdateMessageReactions, error) {
	return []*tg.UpdateMessageReactions{{MsgID: 1}}, nil
}

func (*deletionClient) GetMessages(context.Context, int64, int64, []int) ([]tg.MessageClass, error) {
	return []tg.MessageClass{&tg.MessageEmpty{ID: 2}}, nil
}

func TestDeletedReplyReratesParent(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, &deletionClient{})
	chat := db.Chat{ID: 10}
	parent, err := db.SaveMessage(testMessage(1, time.Minute), chat.ID, m.db)
	requireNoError(t, err)
	reply := testMessage(2, time.Minute)
	reply.FromID = &tg.PeerUser{UserID: 2}
	reply.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: 1}
	reply.Message = "bad"
	_, err = db.SaveMessage(reply, chat.ID, m.db)
	requireNoError(t, err)
	requireNoError(t, db.SaveReplyScores(m.db, []db.ReplyScore{{ChatID: 10, MessageID: 2, ParentID: 1, Score: -8}}))
	requireNoError(t, m.evaluate(t.Context(), chat, parent, tg.MessageReactions{}))

	now := time.Now()
	jobs, err := db.DueRatings(m.db, chat.ID, now.Add(time.Minute), now.Add(-time.Hour), true)
	requireNoError(t, err)
	if len(jobs) != 2 {
		t.Fatalf("expected a rated parent and reply, got %+v", jobs)
	}
	requireNoError(t, db.DeleteMessages(m.db, chat.ID, []int{2, 2, 3}))
	for _, job := range jobs {
		requireNoError(t, db.FinishRating(m.db, job, time.Time{}))
	}
	requireNoError(t, m.rateDue(t.Context(), chat, true))

	var last, negative int
	const query = `SELECT lastScore,negativeReplies FROM message_ratings WHERE chatId=10 AND messageId=1`
	requireNoError(t, m.db.QueryRow(query).Scan(&last, &negative))
	if last != 0 || negative != 0 {
		t.Fatalf("stale parent rating: score=%d negative replies=%d", last, negative)
	}

	// A delayed history page must not resurrect either a known or an unseen reply.
	for _, id := range []int{2, 3} {
		reply.ID = id
		_, err = db.SaveMessage(reply, chat.ID, m.db)
		requireNoError(t, err)
	}
	replies, err := db.GetRepliesForMessagesBetween(m.db, chat.ID, now.Add(-time.Hour), now)
	requireNoError(t, err)
	if len(replies) != 0 {
		t.Fatalf("deleted replies in threshold samples: %+v", replies)
	}
	requireNoError(t, db.DeleteMessages(m.db, chat.ID, []int{2}))
	jobs, err = db.DueRatings(m.db, chat.ID, now.Add(time.Minute), now.Add(-time.Hour), true)
	requireNoError(t, err)
	if len(jobs) != 0 {
		t.Fatalf("replay queued extra work: %+v", jobs)
	}
}

func TestEmptyMessageDeletesOnlyInSourceChat(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, &deletionClient{})
	msg := testMessage(2, time.Minute)
	_, err := db.SaveMessage(msg, 20, m.db)
	requireNoError(t, err)
	saved, err := db.SaveMessage(msg, 10, m.db)
	requireNoError(t, err)
	requireNoError(t, m.rateBatch(t.Context(), db.Chat{ID: 10}, []db.Message{saved}, time.Now(), true))
	if _, err := db.GetMessage(m.db, 10, 2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected deleted message, got %v", err)
	}
	_, err = db.GetMessage(m.db, 20, 2)
	requireNoError(t, err)
}
