package monitor

import (
	"testing"
	"time"

	"github.com/sleroq/reactor/src/db"
)

func TestBackfillThresholdTimes(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, nil)
	// The previous stats migration has already run. These reactions all arrived
	// before polling except the final one, which was added after delivery.
	_, err := m.db.Exec(`
 INSERT INTO backfill_meta VALUES('stats:v2:10:true','done');
 INSERT INTO messages(chatId,id,userId,sentDate,withPhoto,body,forwarded,replyTo)
 SELECT 10,value,1,datetime(100,'unixepoch'),0,'post',1,0 FROM json_each('[1,2,3,4,5,6]');
 INSERT INTO forwards(chatId,messageId,destination,category,score,threshold,forwardedAt)
 SELECT 10,id,'channel:20','text',CASE id WHEN 2 THEN 25 ELSE 24 END,
 CASE WHEN id!=3 THEN 16 END,400 FROM messages;
 INSERT INTO post_support(chatId,groupedId,singleId,scoutIds,closerId,decidedAt,thresholdReachedAt)
 VALUES(10,0,1,'[2,3]',4,150,NULL),(10,0,4,'[]',NULL,150,112),(10,0,5,'[]',NULL,125,NULL);`)
	requireNoError(t, err)
	for id := 1; id <= 6; id++ {
		for i, at := range []int64{450, 135, 120, 110} {
			reaction := db.Reaction{ChatID: 10, MessageID: id,
				UserID: int64(i + 2), Emoticon: "👍", SentDate: time.Unix(at, 0)}
			requireNoError(t, db.SaveReaction(m.db, reaction))
		}
	}
	for range 2 {
		requireNoError(t, m.backfillLocal(t.Context(), time.Now()))
	}
	var count int
	err = m.db.QueryRow(`SELECT count(*) FROM post_support WHERE thresholdReachedAt IS NOT NULL`).Scan(&count)
	requireNoError(t, err)
	if count != 3 {
		t.Fatalf("got %d timed posts; want only matching scores at known thresholds", count)
	}
	err = m.db.QueryRow(`SELECT count(*) FROM post_support WHERE
 (singleId=1 AND thresholdReachedAt=135 AND closerId=4 AND scoutIds='[2,3]' AND decidedAt=150) OR
 (singleId=4 AND thresholdReachedAt=112) OR (singleId=6 AND thresholdReachedAt=135)`).Scan(&count)
	requireNoError(t, err)
	if count != 3 {
		t.Fatal("expected original attribution and frozen times, and a new row for a legacy forward")
	}
}
