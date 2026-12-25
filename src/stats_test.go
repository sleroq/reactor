package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
	"go.uber.org/zap"
)

func TestStatsOptions(t *testing.T) {
	t.Setenv("REACTOR_APP_ID", "123")
	t.Setenv("REACTOR_APP_HASH", "hash")
	t.Setenv("REACTOR_COMMAND_BOT_TOKEN", "token")
	t.Setenv("REACTOR_SESSION_DIR", t.TempDir())
	t.Setenv("REACTOR_CHAT_IDS", "-1001234567890")
	t.Setenv("REACTOR_CHANNEL_ID", "-1001999888777")
	t.Setenv("REACTOR_CHANNEL_ACCESS_HASH", "456")
	t.Setenv("REACTOR_STATS_ADDR", "127.0.0.1:8080")
	t.Setenv("REACTOR_STATS_KEY", "")
	if _, err := prepareOptions(); err == nil {
		t.Fatal("accepted missing key")
	}
	t.Setenv("REACTOR_STATS_KEY", "key")
	opts, err := prepareOptions()
	if err != nil {
		t.Fatal(err)
	}
	if opts.ChatsToMonitor[0].ChannelID != 1234567890 || opts.DestChannels[0].(*tg.InputPeerChannel).ChannelID != 1999888777 {
		t.Fatal("marked IDs not converted")
	}
	t.Setenv("REACTOR_STATS_ADDR", "")
	if _, err := prepareOptions(); err == nil {
		t.Fatal("accepted missing address")
	}
}

func snapshotReader(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stats.db")
	writer, err := db.SetupDBAt(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	reader, err := db.OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	if _, err := reader.Exec(`DELETE FROM messages`); err == nil {
		t.Fatal("snapshot reader allowed writes")
	}

	if err := db.SaveChat(&tg.Channel{ID: 99, Username: "reactor"}, writer); err != nil {
		t.Fatal(err)
	}
	_, err = writer.Exec(`
 INSERT INTO chats(id,accessHash) VALUES (42,0);
 INSERT INTO messages(chatId,id,groupedId,sentDate,withPhoto,userId,body) VALUES
 (42,1,987654321012345678,'2024-03-10 12:00:00+00:00',1,2,''),
 (42,2,987654321012345678,'2024-03-10 12:00:01+00:00',1,2,'');
 INSERT INTO held_posts VALUES(42,2,44),(42,3,14);
 INSERT INTO post_support(chatId,groupedId,singleId,scoutIds,closerId,decidedAt,thresholdReachedAt,decisionRepliesBonus) VALUES
 (42,987654321012345678,0,'[7,8]',8,19,17,5),(42,0,3,'null',NULL,19,18,NULL);
 INSERT INTO forwards VALUES
 (42,1,987654321012345678,'channel:55',55,1,10,'photo',44,25,0),
 (42,1,987654321012345678,'channel:99',99,512,20,'photo',44,26,1);
 INSERT INTO message_ratings(chatId,messageId,groupedId,category,peakScore,lastScore,lastThreshold,
 reactionsPos,reactionsNeg,positiveReplies,repliesBonus,stopWordPenalty,evaluatedAt,
 negativeReplies,repliesPos,repliesNeg,critiqueNeg,sympathyNeg,paidStars) VALUES
 (42,1,987654321012345678,'photo',49,44,27,53,-9,1,0,0,30,1,8,-8,-6,-3,4),
 (42,4,0,'text',1,-1,35,0,-1,0,0,0,35,0,0,0,0,0,0),
 (43,5,0,'text',1,1,35,1,0,0,0,0,35,0,0,0,0,0,0);
 INSERT INTO channel_posts(destChannelId,destMessageId,postedAt,sourceChatId,sourceMessageId,views,forwardsCount,reactionsTotal,reactionsJson) VALUES
 (99,512,21,0,0,412,3,19,'{"❤":12,"🔥":7}'),(99,513,31,42,4,0,0,0,'{}');
 INSERT INTO threshold_history VALUES(42,30,35,26,26,480,0),(42,10,31,23,23,10,1);`)
	if err != nil {
		t.Fatal(err)
	}
	seedVoterDays(t, writer)
	return reader
}

func seedVoterDays(t *testing.T, writer *sql.DB) {
	t.Helper()
	_, err := writer.Exec(`
 INSERT INTO messages(chatId,id,userId,sentDate,withPhoto,body) VALUES
 (42,6,2,'2024-03-10 12:00:00',0,''),(42,7,2,'2024-03-10 12:00:00',0,''),
 (42,8,2,'2024-03-10 12:00:00',0,''),(42,9,8,'2024-03-10 21:00:00',0,''),
 (42,10,8,'2024-03-10 21:00:01',0,''),(42,11,8,'2024-03-10 21:00:02',0,''),
 (42,12,5,'2024-03-10 21:00:00',0,''),(42,13,-1,'2024-03-10 21:00:00',0,''),
 (43,1,2,'2024-03-10 21:00:00',0,'');
 INSERT INTO reply_scores VALUES
 (42,9,1,8,'model',1),(42,10,1,-7,'model',1),(42,11,1,0,'model',1),
 (42,12,1,-4,'model',1),(42,13,1,7,'model',1),(42,2,1,8,'model',1);
 INSERT INTO custom_emoji_scores VALUES(20,'👍',-6,'','model',1);
 INSERT INTO emoji_scores VALUES('❌',-9,'manual',1),('❤',-8,'manual',1);
 INSERT INTO reaction_context_scores VALUES(42,1,'😭',7,'joke','model',1),(42,2,'😭',-3,'sad','model',1);
 INSERT INTO reactions(chatId,messageId,userId,emoticon,documentId,paidStars,sentDate,flags,big) VALUES
 (42,1,8,'😭️',0,0,'2024-03-10 20:59:59',0,0),
 (42,1,8,'👎',0,0,'2024-03-10 21:00:00',0,0),
 (42,2,8,'😭',0,0,'2024-03-10 20:59:59',0,0),
 (42,6,8,'👎',0,0,'2024-03-10 20:59:59',0,0),
 (42,6,8,'⭐',0,4,'2024-03-10 21:00:00',0,0),
 (42,7,8,'👍',20,0,'0001-01-01 00:00:00',0,0),
 (42,8,8,'❌',0,0,'2024-03-10 21:00:00',0,0),
 (42,1,9,'❤️',21,0,'2024-03-10 20:59:59',0,0),
 (42,2,9,'😢',0,0,'2024-03-10 21:00:00',0,0),
 (42,1,2,'👍',0,0,'2024-03-10 12:00:00',0,0),
 (42,1,-1,'⭐',0,4,'2024-03-10 12:00:00',0,0),
 (42,1,12,'🤨',0,0,'2024-03-10 12:00:00',0,0),
 (42,1,13,'unknown',0,0,'2024-03-10 12:00:00',0,0),
 (43,1,8,'🔥',0,0,'2024-03-10 12:00:00',0,0);`)
	if err != nil {
		t.Fatal(err)
	}
}

func decodeSnapshot(t *testing.T, body string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for line := range strings.Lines(body) {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	return records
}

func requestSnapshot(t *testing.T, handler http.Handler, query, auth string, status int) []map[string]any {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/reactor"+query, nil)
	req.Header.Set("Authorization", auth)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != status {
		t.Fatalf("status %d, want %d: %s", rec.Code, status, rec.Body.String())
	}
	if status != http.StatusOK {
		return nil
	}
	if got := rec.Header().Get("Content-Type"); got != "application/x-ndjson; charset=utf-8" {
		t.Fatalf("content type: %s", got)
	}
	return decodeSnapshot(t, rec.Body.String())
}

func checkSnapshotPosts(t *testing.T, records []map[string]any, check func(int, string)) {
	t.Helper()
	check(2, `
	{"type":"post", "messageId":1, "groupedId":"987654321012345678", "category":"photo",
	"decisionRepliesBonus":5,"lastScore":44,"evaluatedAt":"1970-01-01T00:00:30Z","canStillForward":false,
	"status":"forwarded", "score":44, "peakScore":49, "threshold":26, "closerId":8, "scoutIds":[7,8], "reactionsPos":53,
	"reactionsNeg":-9, "critiqueNeg":-6, "sympathyNeg":-3, "paidStars":4,
	"positiveReplies":1, "negativeReplies":1, "repliesPos":8, "repliesNeg":-8, "repliesBonus":0, "stopWordPenalty":0,
	"thresholdReachedAt":"1970-01-01T00:00:17Z",
	"forwardedAt":"1970-01-01T00:00:20Z", "noQuote":true, "destChannelId":-1000000000099,
	"destMessageId":512, "channelReactions":19, "channelReactionsByEmoji":{"❤":12, "🔥":7},
	"channelViews":412, "channelForwards":3, "channelPostedAt":"1970-01-01T00:00:21Z"}`)
	check(3, `
	{"type":"post", "messageId":3, "groupedId":null, "category":"text", "status":"held",
	"decisionRepliesBonus":null,"lastScore":null,"evaluatedAt":null,"canStillForward":false,
	"score":14, "peakScore":14, "threshold":null, "closerId":null, "scoutIds":null, "reactionsPos":0, "reactionsNeg":0,
	"critiqueNeg":0, "sympathyNeg":0, "paidStars":0, "negativeReplies":0, "repliesPos":0, "repliesNeg":0,
	"positiveReplies":0, "repliesBonus":0, "stopWordPenalty":0, "thresholdReachedAt":null, "forwardedAt":null,
	"noQuote":null, "destChannelId":null, "destMessageId":null, "channelReactions":null,
	"channelReactionsByEmoji":null, "channelViews":null, "channelForwards":null,
	"channelPostedAt":null}`)
	if p := records[4]; p["messageId"] != 4.0 || p["status"] != "evaluated" || p["destMessageId"] != 513.0 || p["channelReactions"] != 0.0 {
		t.Error(p)
	}
}

func checkVoterDays(check func(int, string)) {
	check(7, `{"type":"voter_day","day":"2024-03-10","userId":8,"posReactions":1,"critiqueReactions":1,
 "positiveEmojis":{"😭️":1},"critiqueEmojis":{"custom:20":1},
 "sympathyReactions":1,"paidStars":0,"posReplies":0,"negReplies":0,"posScore":7,"negScore":-6}`)
	check(8, `{"type":"voter_day","day":"2024-03-10","userId":9,"posReactions":1,"critiqueReactions":0,
 "positiveEmojis":{"custom:21":1},"critiqueEmojis":{},
 "sympathyReactions":0,"paidStars":0,"posReplies":0,"negReplies":0,"posScore":9,"negScore":0}`)
	check(9, `{"type":"voter_day","day":"2024-03-11","userId":5,"posReactions":0,"critiqueReactions":0,
 "positiveEmojis":{},"critiqueEmojis":{},
 "sympathyReactions":0,"paidStars":0,"posReplies":0,"negReplies":1,"posScore":0,"negScore":-4}`)
	check(10, `{"type":"voter_day","day":"2024-03-11","userId":8,"posReactions":1,"critiqueReactions":1,
 "positiveEmojis":{},"critiqueEmojis":{"❌":1},
 "sympathyReactions":0,"paidStars":4,"posReplies":1,"negReplies":1,"posScore":24,"negScore":-16}`)
	check(11, `{"type":"voter_day","day":"2024-03-11","userId":9,"posReactions":0,"critiqueReactions":0,
 "positiveEmojis":{},"critiqueEmojis":{},
 "sympathyReactions":1,"paidStars":0,"posReplies":0,"negReplies":0,"posScore":0,"negScore":0}`)
}

func checkGeneratedAt(t *testing.T, header map[string]any) {
	t.Helper()
	generated, ok := header["generatedAt"].(string)
	if _, err := time.Parse(time.RFC3339, generated); !ok || err != nil || !strings.HasSuffix(generated, "Z") {
		t.Fatal(header)
	}
	delete(header, "generatedAt")
}

func TestSnapshotForwardEligibility(t *testing.T) {
	writer, err := db.SetupDBAt(filepath.Join(t.TempDir(), "stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	_, err = writer.Exec(`
 INSERT INTO chats(id,accessHash) VALUES (42,0);
 INSERT INTO history_head VALUES (42,8,0,2);
 INSERT INTO backfill_meta VALUES (?,3);
 INSERT INTO messages(chatId,id,groupedId,sentDate,withPhoto,userId,body)
 SELECT 42,value,CASE WHEN value IN (7,8) THEN 123 WHEN value IN (9,10) THEN 124 ELSE 0 END,datetime(value,'unixepoch'),0,2,''
 FROM json_each('[1,2,3,4,5,6,7,8,9,10]');
 UPDATE messages SET forwarded=1 WHERE id=10;
 INSERT INTO message_ratings(chatId,messageId,category,peakScore,lastScore,lastThreshold,evaluatedAt)
 SELECT 42,id,'text',21,20,20,30 FROM messages WHERE id NOT IN (8,10);
 INSERT INTO rating_queue(chatId,messageId) SELECT 42,id FROM messages WHERE id NOT IN (4,7);
 INSERT INTO held_posts VALUES(42,5,21);
 INSERT INTO pending_deliveries(chatId,groupedId,singleId,destination,messageId,noQuote) VALUES(42,0,6,'self',6,1);`, db.ClassifierLiveSinceKey)
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{ChatsToMonitor: []tg.InputPeerChannel{{ChannelID: 42}}}
	opts.Env.StatsKey = "key"
	for _, key := range []string{"", "enabled"} {
		opts.Env.Classifier.APIKey = key
		records := requestSnapshot(t, statsHandler(writer, opts, zap.NewNop().Sugar()), "", "Bearer key", 200)
		for index, id := range []int{1, 2, 3, 4, 5, 6, 7, 9} {
			want := id == 3 || id == 7 || (id == 2 && key == "")
			if got := records[index+2]["canStillForward"]; got != want {
				t.Errorf("post %d, classifier %t: canStillForward=%v, want %t", id, key != "", got, want)
			}
		}
	}
}

func TestStatsSnapshot(t *testing.T) {
	reader := snapshotReader(t)
	opts := Options{
		ChatsToMonitor: []tg.InputPeerChannel{{ChannelID: 42}},
		DestChannels:   []tg.InputPeerClass{&tg.InputPeerChannel{ChannelID: 99}},
	}
	opts.Env.StatsKey = "key"
	opts.Env.TargetForwardsPerDay = 3
	opts.Env.Thresholds.Text = 31

	request := func(query, auth string, status int) []map[string]any {
		t.Helper()
		return requestSnapshot(t, statsHandler(reader, opts, zap.NewNop().Sugar()), query, auth, status)
	}

	request("", "", 401)
	request("", "Bearer bad", 401)
	request("?chatId=43", "Bearer key", 400)
	records := request("", "Bearer key", 200)
	if len(records) != 13 {
		t.Fatalf("expected 13 unique lines: %v", records)
	}
	checkGeneratedAt(t, records[0])

	check := func(index int, want string) {
		t.Helper()
		var expected map[string]any
		if err := json.Unmarshal([]byte(want), &expected); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(records[index], expected) {
			t.Errorf("record %d: got %v want %v", index, records[index], expected)
		}
	}
	check(0, `{"source":"reactor","version":1,"chatId":-1000000000042}`)
	check(1, `
	{"type":"meta", "coverageFrom":"2024-03-10T12:00:00Z", "destChannelId":-1000000000099,
	"destChannelUsername":"reactor", "targetForwardsPerDay":3, "thresholds":{"text":35,
	"photo":26, "forward":26}}`)
	checkSnapshotPosts(t, records, check)
	check(5, `
	{"type":"threshold", "recordedAt":"1970-01-01T00:00:10Z", "text":31, "photo":23, "forward":23,
	"samples":10, "estimated":true}`)
	check(6, `
	{"type":"threshold", "recordedAt":"1970-01-01T00:00:30Z", "text":35, "photo":26, "forward":26,
	"samples":480, "estimated":false}`)
	checkVoterDays(check)
	check(12, `{"count":11}`)

	opts.ChatsToMonitor = append(opts.ChatsToMonitor, tg.InputPeerChannel{ChannelID: 44})
	opts.DestChannels = nil
	request("", "Bearer key", 400)
	request("?chatId=42", "Bearer key", 200)
	records = request("?chatId=-1000000000044", "Bearer key", 200)
	check(1, `
	{"type":"meta", "coverageFrom":null, "destChannelId":null, "destChannelUsername":null,
	"targetForwardsPerDay":3, "thresholds":{"text":31, "photo":0, "forward":0}}`)
	check(2, `{"count":1}`)
}
