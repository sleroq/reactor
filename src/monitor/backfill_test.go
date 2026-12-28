package monitor

import (
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

func TestRateBreakdown(t *testing.T) {
	cutoff := time.Unix(100, 0)
	reactions := []db.Reaction{
		{UserID: 1, Emoticon: "👍"}, {UserID: 1, Emoticon: "🔥"},
		{UserID: 2, Emoticon: "👎"}, {UserID: 3, Emoticon: "👎", DocumentID: 42},
		{UserID: 4, Emoticon: "❤", DocumentID: 21}, {UserID: 5, Emoticon: "🔥", SentDate: cutoff.Add(time.Second)},
	}
	replies := []db.Message{{UserID: 1, Body: "+"}, {UserID: 2, Body: "кек"}, {UserID: 7, Body: "+"}, {UserID: 7, Body: "++"},
		{UserID: 8, Body: "мяу"}, {UserID: 9, Body: "мяу"}, {UserID: 9, Body: "+", SentDate: cutoff.Add(time.Second)}}
	for _, tc := range []struct {
		name  string
		msg   db.Message
		r     []db.Reaction
		reply []db.Message
		want  RatingBreakdown
	}{
		{"custom alt fallback", db.Message{}, reactions, nil, RatingBreakdown{ReactionsPos: 17, ReactionsNeg: -16, CritiqueNeg: -16, Score: 1}},
		{"reply only", db.Message{}, nil, replies, RatingBreakdown{PositiveReplies: 3, RepliesPos: 24, RepliesBonus: 24, Score: 24}},
		{"upgrades and penalty", db.Message{UserID: 9, Body: "МЯУ мяу"}, reactions, replies, RatingBreakdown{ReactionsPos: 17, ReactionsNeg: -16, CritiqueNeg: -16, PositiveReplies: 2, RepliesPos: 10, RepliesBonus: 10, StopWordPenalty: -30, Score: -19}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := rateMessageBreakdown(tc.r, tc.reply, tc.msg, cutoff, scoreContext{})
			if b != tc.want || b.RepliesBonus != b.RepliesPos+b.RepliesNeg || b.Score != b.ReactionsPos+b.ReactionsNeg+b.RepliesBonus+b.StopWordPenalty {
				t.Fatalf("got %+v; want %+v", b, tc.want)
			}
		})
	}
}

func TestLegacyStatsBackfill(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, nil)
	m.options.ThresholdHistoryWindow = 24 * time.Hour
	m.options.ThresholdMaturityAge = 6 * time.Hour
	m.options.Thresholds = Thresholds{TextMax: 40, PhotoMax: 40, ForwardMax: 40}
	m.options.TargetForwardsPerDay = 1
	start := time.Date(2025, 2, 1, 6, 0, 0, 0, time.UTC)
	now := start.Add(4 * 24 * time.Hour)

	seedLegacyStats(t, m, start)

	for range 2 {
		if err := m.backfillLocal(t.Context(), now); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]int{
		`SELECT count(*) FROM forwards`: 1,
		`SELECT score FROM forwards WHERE chatId=10 AND messageId=1 AND category='photo' AND destination='channel:20' AND destChannelId=20 AND forwardedAt IS NULL AND threshold IS NULL AND noQuote=1`: 10,
		`SELECT count(*) FROM message_ratings`: 4,
		`SELECT repliesBonus FROM message_ratings WHERE messageId=1 AND peakScore=10 AND lastScore=10 AND reactionsPos=8 AND positiveReplies=1`: 2,
		`SELECT stopWordPenalty FROM message_ratings WHERE messageId=3`:                                                                         -10,
		`SELECT lastScore FROM message_ratings WHERE messageId=5`:                                                                               0,
		`SELECT count(*) FROM threshold_history WHERE estimated=1`:                                                                              2,
		`SELECT textThreshold FROM threshold_history WHERE estimated=0`:                                                                         30,
		`SELECT photoThreshold FROM threshold_history WHERE sampleCount=7 AND recordedAt=unixepoch('2025-02-02 12:00:00')`:                      8,
	} {
		var got int
		if err := m.db.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Errorf("%s: %d %v want %d", query, got, err, want)
		}
	}
}

func seedLegacyStats(t *testing.T, m *Monitor, start time.Time) {
	t.Helper()
	for id := 1; id <= 7; id++ {
		msg := &tg.Message{ID: id, Date: int(start.Unix()), FromID: &tg.PeerUser{UserID: 99}}
		switch id {
		case 1, 2:
			msg.GroupedID = 1234
			msg.Media = &tg.MessageMediaPhoto{}
		case 3:
			msg.Message = "мяу"
		case 4:
			msg.FromID = &tg.PeerUser{UserID: 1}
			msg.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: 2}
			msg.Message = "+"
			msg.Date += 7 * 3600
		}
		if _, err := db.SaveMessage(msg, 10, m.db); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int{2, 6} {
		reaction := db.Reaction{ChatID: 10, MessageID: id, UserID: 1, Emoticon: "👍", SentDate: start}
		if err := db.SaveReaction(m.db, reaction); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.db.Exec(`UPDATE messages SET forwarded=1 WHERE id=2; INSERT INTO held_posts VALUES(10,5,50)`); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveThresholds(m.db, 10, start.Add(48*time.Hour), db.ThresholdSample{Text: 30}, false); err != nil {
		t.Fatal(err)
	}
}

func TestRefreshLegacyBreakdown(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, nil)
	now := time.Now()
	_, err := m.db.Exec(`
 INSERT INTO backfill_meta VALUES('stats:v3:10:true','done');
 INSERT INTO messages(chatId,id,userId,sentDate,withPhoto,body,forwarded,replyTo) VALUES
 (10,1,1,datetime('now'),0,'post',1,0),(10,2,2,datetime('now'),0,'good',0,1),(10,3,3,datetime('now'),0,'bad',0,1);
 INSERT INTO reply_scores(chatId,messageId,parentId,score,model,scoredAt) VALUES(10,2,1,8,'model',1),(10,3,1,-8,'model',1);
 INSERT INTO reactions(chatId,messageId,userId,emoticon,sentDate,flags,big) VALUES
 (10,1,4,'🤡',datetime('now'),0,0),(10,1,5,'😢',datetime('now'),0,0),(10,1,6,'⭐',datetime('now'),0,0),(10,1,6791448319,'❤',datetime('now'),0,0);
 INSERT INTO message_ratings(chatId,messageId,category,peakScore,lastScore,lastThreshold,evaluatedAt) VALUES(10,1,'text',40,4,30,1);
 INSERT INTO forwards(chatId,messageId,destination,category,score,threshold,forwardedAt) VALUES(10,1,'channel:20','text',40,32,1);`)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.backfillLocal(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	var count int
	err = m.db.QueryRow(`SELECT count(*) FROM message_ratings r JOIN forwards f USING(chatId,messageId)
 WHERE peakScore=-12 AND lastScore=-12 AND lastThreshold=30 AND f.score=40 AND f.threshold=32 AND f.forwardedAt=1
 AND positiveReplies=1 AND negativeReplies=1 AND repliesBonus=0 AND repliesPos=8 AND repliesNeg=-8
 AND critiqueNeg=-7 AND sympathyNeg=-5`).Scan(&count)
	if err != nil || count != 1 {
		t.Fatalf("refreshed ratings: %d %v", count, err)
	}
}

func TestRerateAlbumAndSkipUnratedParents(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, nil)
	seedLegacyStats(t, m, time.Now())
	rating := db.Rating{ChatID: 10, MessageID: 1, GroupedID: 1234, Category: "photo", Score: 30}
	requireNoError(t, db.SaveRating(m.db, rating))
	requireNoError(t, m.RerateParents(10, []int{2, 6}))
	check := func(want int) {
		t.Helper()
		var count, last, peak int
		requireNoError(t, m.db.QueryRow(`SELECT (SELECT count(*) FROM message_ratings),lastScore,peakScore
			FROM message_ratings WHERE chatId=10 AND messageId=1`).Scan(&count, &last, &peak))
		if count != 1 || last != want || peak != want {
			t.Fatalf("count=%d last=%d peak=%d, want one rating at %d", count, last, peak, want)
		}
	}
	check(10)
	requireNoError(t, db.SetUserIgnored(m.db, db.IgnoredUser{ID: 1}, true))
	requireNoError(t, m.RerateUser(1))
	check(0)
}

func TestRatingHistoryAfterForward(t *testing.T) {
	t.Chdir(t.TempDir())
	m := newWatcher(t, &historyClient{})
	var msg db.Message
	for _, id := range []int{2, 3} {
		tgMsg := testMessage(id, time.Minute)
		tgMsg.GroupedID = 32
		var err error
		msg, err = db.SaveMessage(tgMsg, 10, m.db)
		requireNoError(t, err)
	}
	msg.Forwarded = true
	for _, emoji := range []string{"❤", "👎", ""} {
		var update tg.MessageReactions
		if emoji != "" {
			update.Results = []tg.ReactionCount{{Count: 1}}
			update.RecentReactions = []tg.MessagePeerReaction{{
				PeerID: &tg.PeerUser{UserID: 2}, Reaction: &tg.ReactionEmoji{Emoticon: emoji},
			}}
		}
		requireNoError(t, m.evaluate(t.Context(), db.Chat{ID: 10}, msg, update))
	}
	// A split history page can reveal a lower ID after evaluation.
	older := testMessage(1, time.Minute)
	older.GroupedID = 32
	if _, err := db.SaveMessage(older, 10, m.db); err != nil {
		t.Fatal(err)
	}
	var peak, last, samples int
	err := m.db.QueryRow(`SELECT peakScore,lastScore,(SELECT count(*) FROM threshold_history WHERE estimated=0)
 FROM message_ratings WHERE messageId=1 AND lastThreshold=0`).Scan(&peak, &last, &samples)
	if err != nil || peak != 9 || last != 0 || samples != 1 {
		t.Fatalf("peak=%d last=%d samples=%d err=%v", peak, last, samples, err)
	}
}
