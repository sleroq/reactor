package db

import (
	"database/sql"
	"math"
	"strings"
	"time"

	"github.com/go-faster/errors"
)

const (
	phraseFallbackMinSamples = 5
	phraseFallbackMinPct     = 85
)

type ReplyScore struct {
	ChatID        int64
	MessageID     int
	ParentID      int
	Score         int
	Model         string
	Phrase        string
	Label         string
	Confidence    string
	Reason        string
	PromptVersion int
}

type ReplyScoreEntry struct {
	Score         int
	Label         string
	Confidence    string
	Reason        string
	Model         string
	PromptVersion int
}

type ReplyPair struct {
	ChatID      int64
	ReplyID     int
	ReplyBody   string
	ParentID    int
	ParentBody  string
	ParentPhoto bool
	ParentFwd   bool
}

const scoreSchema = `
CREATE INDEX IF NOT EXISTS messages_chat_reply_id ON messages(chatId, id DESC) WHERE replyTo > 0;
CREATE TABLE IF NOT EXISTS reply_scores (
	chatId INTEGER NOT NULL,
	messageId INTEGER NOT NULL,
	parentId INTEGER NOT NULL,
	score INTEGER NOT NULL,
	model TEXT NOT NULL,
	scoredAt INTEGER NOT NULL,
	label TEXT NOT NULL DEFAULT '',
	confidence TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	promptVersion INTEGER NOT NULL DEFAULT 1,
	PRIMARY KEY(chatId, messageId)
);
CREATE INDEX IF NOT EXISTS reply_scores_parent ON reply_scores(chatId, parentId);
CREATE TABLE IF NOT EXISTS phrase_fallbacks (
	phrase TEXT PRIMARY KEY,
	posCount INTEGER NOT NULL DEFAULT 0,
	negCount INTEGER NOT NULL DEFAULT 0,
	noneCount INTEGER NOT NULL DEFAULT 0,
	posSum INTEGER NOT NULL DEFAULT 0,
	negSum INTEGER NOT NULL DEFAULT 0,
	updatedAt INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS custom_emoji_scores (
	documentId INTEGER PRIMARY KEY,
	alt TEXT NOT NULL DEFAULT '',
	score INTEGER NOT NULL,
	reason TEXT NOT NULL DEFAULT '',
	source TEXT NOT NULL,
	updatedAt INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS reaction_context_scores (
	chatId INTEGER NOT NULL,
	messageId INTEGER NOT NULL,
	emoticon TEXT NOT NULL,
	score INTEGER NOT NULL,
	reason TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL,
	scoredAt INTEGER NOT NULL,
	PRIMARY KEY(chatId, messageId, emoticon)
);
CREATE TRIGGER IF NOT EXISTS clear_edited_reaction_context AFTER UPDATE OF body ON messages
WHEN OLD.body != NEW.body BEGIN
	DELETE FROM reaction_context_scores WHERE chatId=NEW.chatId AND messageId=NEW.id;
END;
CREATE TRIGGER IF NOT EXISTS rerate_edited_message AFTER UPDATE OF body ON messages
WHEN OLD.body != NEW.body BEGIN
	DELETE FROM reply_scores WHERE chatId=NEW.chatId AND (messageId=NEW.id OR parentId=NEW.id);
	INSERT OR REPLACE INTO rating_queue(chatId,messageId,due)
		SELECT chatId,id,unixepoch() FROM live_messages
		WHERE chatId=NEW.chatId AND id IN (NEW.id, NEW.replyTo) AND id>0;
END;
CREATE TABLE IF NOT EXISTS emoji_scores (
	emoticon TEXT PRIMARY KEY,
	score INTEGER NOT NULL,
	source TEXT NOT NULL,
	updatedAt INTEGER NOT NULL
);`

func setupScores(db *sql.DB) error {
	if _, err := db.Exec(scoreSchema); err != nil {
		return err
	}

	const query = `SELECT EXISTS(SELECT 1 FROM pragma_table_info('reply_scores') WHERE name = ? COLLATE NOCASE)`
	for _, column := range []struct{ name, definition string }{
		{"label", "TEXT NOT NULL DEFAULT ''"},
		{"confidence", "TEXT NOT NULL DEFAULT ''"},
		{"reason", "TEXT NOT NULL DEFAULT ''"},
		{"promptVersion", "INTEGER NOT NULL DEFAULT 1"},
	} {
		var exists bool
		if err := db.QueryRow(query, column.name).Scan(&exists); err != nil {
			return errors.Errorf("checking reply_scores.%s: %w", column.name, err)
		}
		if !exists {
			if _, err := db.Exec(`ALTER TABLE reply_scores ADD COLUMN ` + column.name + " " + column.definition); err != nil {
				return errors.Errorf("adding reply_scores.%s: %w", column.name, err)
			}
		}
	}
	return runBackfillOnce(db, "phrase-fallbacks:v2", func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM phrase_fallbacks`)
		return err
	})
}

// SaveReplyScores counts accepted, non-refused classifications toward phrase fallbacks.
func SaveReplyScores(database *sql.DB, scores []ReplyScore) error {
	if len(scores) == 0 {
		return nil
	}
	tx, err := database.Begin()
	if err != nil {
		return errors.Errorf("starting reply score save: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().Unix()
	for _, s := range scores {
		if err := saveReplyScore(tx, s, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return errors.Errorf("committing reply scores: %w", err)
	}
	return nil
}

func saveReplyScore(tx *sql.Tx, s ReplyScore, now int64) error {
	if s.PromptVersion == 0 {
		s.PromptVersion = 1
	}
	res, err := tx.Exec(`
		INSERT INTO reply_scores (chatId, messageId, parentId, score, label, confidence, reason, model, promptVersion, scoredAt)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(chatId, messageId) DO UPDATE SET
			score=excluded.score, label=excluded.label, confidence=excluded.confidence,
			reason=excluded.reason, model=excluded.model, promptVersion=excluded.promptVersion,
			scoredAt=excluded.scoredAt
		WHERE excluded.promptVersion > reply_scores.promptVersion OR reply_scores.model = 'refused'`,
		s.ChatID, s.MessageID, s.ParentID, s.Score, s.Label, s.Confidence, s.Reason, s.Model, s.PromptVersion, now,
	)
	if err != nil {
		return errors.Errorf("saving reply score: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return errors.Errorf("checking saved reply score: %w", err)
	}
	if affected == 0 || s.Phrase == "" || s.Model == "refused" {
		return nil
	}
	return updatePhraseFallback(tx, s, now)
}

func updatePhraseFallback(tx *sql.Tx, s ReplyScore, now int64) error {
	var posCount, negCount, noneCount, posSum, negSum int
	switch {
	case s.Score > 0:
		posCount, posSum = 1, s.Score
	case s.Score < 0:
		negCount, negSum = 1, s.Score
	default:
		noneCount = 1
	}
	_, err := tx.Exec(`
		INSERT INTO phrase_fallbacks (phrase, posCount, negCount, noneCount, posSum, negSum, updatedAt)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(phrase) DO UPDATE SET
			posCount = posCount + excluded.posCount,
			negCount = negCount + excluded.negCount,
			noneCount = noneCount + excluded.noneCount,
			posSum = posSum + excluded.posSum,
			negSum = negSum + excluded.negSum,
			updatedAt = excluded.updatedAt`,
		s.Phrase, posCount, negCount, noneCount, posSum, negSum, now,
	)
	if err != nil {
		return errors.Errorf("updating phrase fallback: %w", err)
	}
	return nil
}

func GetReplyScoresForParent(database *sql.DB, chatID int64, parentID int) (map[int]int, error) {
	return LoadParentReplyScores(database, chatID, parentID, nil)
}

func LoadParentReplyScores(database *sql.DB, chatID int64, parentID int, models map[int]string) (map[int]int, error) {
	entries, err := LoadParentReplyEntries(database, chatID, parentID)
	if err != nil {
		return nil, err
	}
	return replyScores(entries, models), nil
}

func GetReplyScoresForMessagesBetween(database *sql.DB, chatID int64, start, end time.Time) (map[int]int, error) {
	entries, err := GetReplyEntriesForMessagesBetween(database, chatID, start, end)
	if err != nil {
		return nil, err
	}
	return replyScores(entries, nil), nil
}

func GetReplyScoresForRange(database *sql.DB, chatID int64, after, last int) (map[int]int, error) {
	entries, err := GetReplyEntriesForRange(database, chatID, after, last)
	if err != nil {
		return nil, err
	}
	return replyScores(entries, nil), nil
}

func replyScores(entries map[int]ReplyScoreEntry, models map[int]string) map[int]int {
	scores := make(map[int]int, len(entries))
	for id, entry := range entries {
		scores[id] = entry.Score
		if models != nil {
			models[id] = entry.Model
		}
	}
	return scores
}

const selectReplyEntries = `SELECT rs.messageId, rs.score, rs.label, rs.confidence, rs.reason, rs.model, rs.promptVersion
	FROM reply_scores rs `

func LoadParentReplyEntries(database *sql.DB, chatID int64, parentID int) (map[int]ReplyScoreEntry, error) {
	rows, err := database.Query(selectReplyEntries+`WHERE rs.chatId=? AND rs.parentId=?`, chatID, parentID)
	if err != nil {
		return nil, errors.Errorf("querying parent reply entries: %w", err)
	}
	return scanReplyEntries(rows)
}

func GetReplyEntriesForMessagesBetween(database *sql.DB, chatID int64, start, end time.Time) (map[int]ReplyScoreEntry, error) {
	rows, err := database.Query(selectReplyEntries+`
		JOIN messages p ON p.chatId=rs.chatId AND p.id=rs.parentId
		WHERE rs.chatId=? AND unixepoch(p.sentDate)>=? AND unixepoch(p.sentDate)<?`,
		chatID, start.Unix(), end.Unix())
	if err != nil {
		return nil, errors.Errorf("querying reply entries between dates: %w", err)
	}
	return scanReplyEntries(rows)
}

func GetReplyEntriesForRange(database scoreReader, chatID int64, after, last int) (map[int]ReplyScoreEntry, error) {
	const query = selectReplyEntries + `WHERE rs.chatId=? AND rs.parentId>? AND rs.parentId<=?`
	rows, err := database.Query(query, chatID, after, last)
	if err != nil {
		return nil, errors.Errorf("querying reply entries for range: %w", err)
	}
	return scanReplyEntries(rows)
}

func GetReplyEntriesForParents(database *sql.DB, chatID int64, parentIDs []int) (map[int]ReplyScoreEntry, error) {
	const query = selectReplyEntries + `WHERE rs.chatId=? AND rs.parentId IN (SELECT value FROM json_each(?))`
	rows, err := queryMessageIDs(database, query, chatID, parentIDs)
	if err != nil {
		return nil, errors.Errorf("querying reply entries for parents: %w", err)
	}
	return scanReplyEntries(rows)
}

func scanReplyEntries(rows *sql.Rows) (map[int]ReplyScoreEntry, error) {
	defer func() { _ = rows.Close() }()
	out := make(map[int]ReplyScoreEntry)
	for rows.Next() {
		var id int
		var entry ReplyScoreEntry
		if err := rows.Scan(&id, &entry.Score, &entry.Label, &entry.Confidence, &entry.Reason, &entry.Model, &entry.PromptVersion); err != nil {
			return nil, errors.Errorf("scanning reply entry: %w", err)
		}
		out[id] = entry
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Errorf("iterating reply entries: %w", err)
	}
	return out, nil
}

// LoadPhraseFallbacks returns normalized short phrases that have accumulated
// enough model classifications with high polarity consensus.
func LoadPhraseFallbacks(database *sql.DB) (map[string]int, error) {
	rows, err := database.Query(`
		SELECT phrase, posCount, negCount, noneCount, posSum, negSum
		FROM phrase_fallbacks
		WHERE (posCount + negCount + noneCount) >= ?`,
		phraseFallbackMinSamples,
	)
	if err != nil {
		return nil, errors.Errorf("querying phrase fallbacks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]int)
	for rows.Next() {
		var phrase string
		var posCount, negCount, noneCount, posSum, negSum int
		if err := rows.Scan(&phrase, &posCount, &negCount, &noneCount, &posSum, &negSum); err != nil {
			return nil, errors.Errorf("scanning phrase fallback: %w", err)
		}
		total := posCount + negCount + noneCount
		switch {
		case posCount*100 >= total*phraseFallbackMinPct:
			out[phrase] = int(math.Round(float64(posSum) / float64(posCount)))
		case negCount*100 >= total*phraseFallbackMinPct:
			out[phrase] = int(math.Round(float64(negSum) / float64(negCount)))
		case noneCount*100 >= total*phraseFallbackMinPct:
			out[phrase] = 0
		}
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Errorf("iterating phrase fallbacks: %w", err)
	}
	return out, nil
}

// SaveEmojiScore stores a model- or manually-assigned score for a normalized emoticon.
// Manual overrides are preserved across model updates.
func SaveEmojiScore(database *sql.DB, emoticon string, score int, source string) error {
	_, err := database.Exec(`
		INSERT INTO emoji_scores (emoticon, score, source, updatedAt)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(emoticon) DO UPDATE SET
			score = excluded.score,
			source = excluded.source,
			updatedAt = excluded.updatedAt
		WHERE emoji_scores.source != 'manual' OR excluded.source = 'manual'`,
		emoticon, score, source, time.Now().Unix(),
	)
	if err != nil {
		return errors.Errorf("saving emoji score: %w", err)
	}
	return nil
}

func LoadEmojiScores(database *sql.DB) (map[string]int, error) {
	return LoadEmojiScoresWithSources(database, nil)
}

type EmojiScoreEntry struct {
	Score  int
	Reason string
	Source string
}

func LoadEmojiScoresWithSources(database *sql.DB, sources map[string]string) (map[string]int, error) {
	entries, err := LoadEmojiScoreEntries(database)
	if err != nil {
		return nil, err
	}
	scores := make(map[string]int, len(entries))
	for emoji, entry := range entries {
		scores[emoji] = entry.Score
		if sources != nil {
			sources[emoji] = entry.Source
		}
	}
	return scores, nil
}

type scoreReader interface {
	Query(string, ...any) (*sql.Rows, error)
}

func LoadEmojiScoreEntries(database scoreReader) (map[string]EmojiScoreEntry, error) {
	rows, err := database.Query(`SELECT emoticon, score, source FROM emoji_scores`)
	if err != nil {
		return nil, errors.Errorf("querying emoji scores: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]EmojiScoreEntry)
	for rows.Next() {
		var emoji string
		var entry EmojiScoreEntry
		if err := rows.Scan(&emoji, &entry.Score, &entry.Source); err != nil {
			return nil, errors.Errorf("scanning emoji score: %w", err)
		}
		out[emoji] = entry
	}
	return out, rows.Err()
}

func SaveCustomEmojiScore(database *sql.DB, documentID int64, alt string, score int, reason, source string) error {
	_, err := database.Exec(`
		INSERT INTO custom_emoji_scores (documentId, alt, score, reason, source, updatedAt)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(documentId) DO UPDATE SET
			alt = excluded.alt, score = excluded.score, reason = excluded.reason,
			source = excluded.source, updatedAt = excluded.updatedAt
		WHERE custom_emoji_scores.source != 'manual' OR excluded.source = 'manual'`,
		documentID, alt, score, reason, source, time.Now().Unix())
	if err != nil {
		return errors.Errorf("saving custom emoji score: %w", err)
	}
	return nil
}

func LoadCustomEmojiScores(database scoreReader) (map[int64]EmojiScoreEntry, error) {
	rows, err := database.Query(`SELECT documentId, score, reason, source FROM custom_emoji_scores`)
	if err != nil {
		return nil, errors.Errorf("querying custom emoji scores: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[int64]EmojiScoreEntry)
	for rows.Next() {
		var id int64
		var entry EmojiScoreEntry
		if err := rows.Scan(&id, &entry.Score, &entry.Reason, &entry.Source); err != nil {
			return nil, errors.Errorf("scanning custom emoji score: %w", err)
		}
		out[id] = entry
	}
	return out, rows.Err()
}

func SaveReactionContextScore(database *sql.DB, chatID int64, messageID int, emoticon string, score int, reason, model string) error {
	_, err := database.Exec(`
		INSERT INTO reaction_context_scores (chatId, messageId, emoticon, score, reason, model, scoredAt)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(chatId, messageId, emoticon) DO UPDATE SET
			score = excluded.score, reason = excluded.reason, model = excluded.model, scoredAt = excluded.scoredAt`,
		chatID, messageID, emoticon, score, reason, model, time.Now().Unix())
	if err != nil {
		return errors.Errorf("saving contextual reaction score: %w", err)
	}
	return nil
}

const selectContextScores = `SELECT s.messageId, s.emoticon, s.score, s.reason FROM reaction_context_scores s `

func GetReactionContextScoresForParent(database *sql.DB, chatID int64, messageID int) (map[string]EmojiScoreEntry, error) {
	rows, err := database.Query(selectContextScores+`WHERE s.chatId=? AND s.messageId=?`, chatID, messageID)
	if err != nil {
		return nil, errors.Errorf("querying contextual reaction scores: %w", err)
	}
	scores, err := scanContextScores(rows)
	return scores[messageID], err
}

func GetReactionContextScoresForMessagesBetween(database *sql.DB, chatID int64, start, end time.Time) (map[int]map[string]EmojiScoreEntry, error) {
	rows, err := database.Query(selectContextScores+`
		JOIN messages m ON m.chatId=s.chatId AND m.id=s.messageId
		WHERE s.chatId=? AND m.sentDate BETWEEN ? AND ?`, chatID, start, end)
	if err != nil {
		return nil, errors.Errorf("querying contextual reaction scores between dates: %w", err)
	}
	return scanContextScores(rows)
}

func GetReactionContextScoresForRange(database scoreReader, chatID int64, after, last int) (map[int]map[string]EmojiScoreEntry, error) {
	const query = selectContextScores + `WHERE s.chatId=? AND s.messageId>? AND s.messageId<=?`
	rows, err := database.Query(query, chatID, after, last)
	if err != nil {
		return nil, errors.Errorf("querying contextual reaction scores for range: %w", err)
	}
	return scanContextScores(rows)
}

func GetReactionContextScoresForParents(database *sql.DB, chatID int64, parentIDs []int) (map[int]map[string]EmojiScoreEntry, error) {
	const query = selectContextScores + `WHERE s.chatId=? AND s.messageId IN (SELECT value FROM json_each(?))`
	rows, err := queryMessageIDs(database, query, chatID, parentIDs)
	if err != nil {
		return nil, errors.Errorf("querying contextual reaction scores for parents: %w", err)
	}
	return scanContextScores(rows)
}

func scanContextScores(rows *sql.Rows) (map[int]map[string]EmojiScoreEntry, error) {
	defer func() { _ = rows.Close() }()
	out := make(map[int]map[string]EmojiScoreEntry)
	for rows.Next() {
		var id int
		var emoji string
		entry := EmojiScoreEntry{Source: "context"}
		if err := rows.Scan(&id, &emoji, &entry.Score, &entry.Reason); err != nil {
			return nil, errors.Errorf("scanning contextual reaction score: %w", err)
		}
		if out[id] == nil {
			out[id] = make(map[string]EmojiScoreEntry)
		}
		out[id][emoji] = entry
	}
	return out, rows.Err()
}

const ClassifierLiveSinceKey = "classifier:v1:live_since"

func EnsureClassifierLiveSince(database *sql.DB, now time.Time) (int64, error) {
	const insert = `INSERT OR IGNORE INTO backfill_meta(key,value) VALUES(?,?)`
	if _, err := database.Exec(insert, ClassifierLiveSinceKey, now.Unix()); err != nil {
		return 0, errors.Errorf("setting classifier live timestamp: %w", err)
	}
	var since int64
	if err := database.QueryRow(`SELECT value FROM backfill_meta WHERE key=?`, ClassifierLiveSinceKey).Scan(&since); err != nil {
		return 0, errors.Errorf("reading classifier live timestamp: %w", err)
	}
	return since, nil
}

const eligibleReplies = `
 FROM messages r INDEXED BY messages_chat_reply_id
 CROSS JOIN messages p ON p.chatId = r.chatId AND p.id = r.replyTo
 LEFT JOIN reply_scores rs ON rs.chatId = r.chatId AND rs.messageId = r.id AND rs.promptVersion >= ?
 WHERE r.replyTo > 0 AND r.userId != p.userId
 AND NOT EXISTS (SELECT 1 FROM ignored_users iu WHERE iu.userId = r.userId)
 AND NOT EXISTS (SELECT 1 FROM deleted_messages d WHERE d.chatId=r.chatId AND d.messageId IN (r.id,p.id))
 AND trim(r.body) != '' AND substr(ltrim(r.body), 1, 1) != '/'
`

func countReplyBackfillQuery(n int) string {
	placeholders := "?" + strings.Repeat(",?", n-1)
	return `SELECT count(rs.messageId), count(*) - count(rs.messageId)` + eligibleReplies +
		` AND r.chatId IN (` + placeholders + ")"
}

func CountReplyBackfill(database *sql.DB, chatIDs []int64, minPromptVersion int) (scored, remaining int64, err error) {
	if len(chatIDs) == 0 {
		return 0, 0, nil
	}
	args := make([]any, len(chatIDs)+1)
	args[0] = max(minPromptVersion, 1)
	for i, id := range chatIDs {
		args[i+1] = id
	}
	query := countReplyBackfillQuery(len(chatIDs))
	if err := database.QueryRow(query, args...).Scan(&scored, &remaining); err != nil {
		return 0, 0, errors.Errorf("counting reply backfill: %w", err)
	}
	return scored, remaining, nil
}

const unscoredRepliesQuery = `SELECT r.chatId, r.id, r.body, p.id, p.body, p.withPhoto, (p.fwdFromChannel != 0 OR p.fwdFromUser != 0)` + eligibleReplies + `
 AND r.chatId = ? AND rs.messageId IS NULL AND r.id < ?
 ORDER BY r.id DESC LIMIT ?`

// UnscoredReplies starts at the newest reply when beforeID is zero.
func UnscoredReplies(database *sql.DB, chatID int64, limit, beforeID, minPromptVersion int) ([]ReplyPair, error) {
	if beforeID <= 0 {
		beforeID = math.MaxInt
	}
	rows, err := database.Query(unscoredRepliesQuery, max(minPromptVersion, 1), chatID, beforeID, limit)
	if err != nil {
		return nil, errors.Errorf("querying unscored replies: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []ReplyPair
	for rows.Next() {
		var pair ReplyPair
		if err := rows.Scan(
			&pair.ChatID, &pair.ReplyID, &pair.ReplyBody,
			&pair.ParentID, &pair.ParentBody, &pair.ParentPhoto, &pair.ParentFwd,
		); err != nil {
			return nil, errors.Errorf("scanning unscored reply: %w", err)
		}
		out = append(out, pair)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Errorf("iterating unscored replies: %w", err)
	}
	return out, nil
}
