package monitor

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-faster/errors"
	"github.com/sleroq/reactor/src/classifier"
	"github.com/sleroq/reactor/src/db"
	"github.com/sleroq/reactor/src/helpers"
)

// Classifier scores chat replies and reactions via an external model.
type Classifier interface {
	Model() string
	ScoreReplies(ctx context.Context, inputs []classifier.ReplyInput) (map[int]classifier.ReplyVerdict, error)
	ScoreEmoji(ctx context.Context, emoticon string) (int, error)
	ScoreCustomEmoji(ctx context.Context, alt string, image []byte, mimeType string) (int, string, error)
	ScoreContextualReaction(ctx context.Context, in classifier.ReactionContextInput) (int, string, error)
}

type scoreContext struct {
	observe         func(db.Reaction, int)
	trace           *ratingTrace
	replyScores     map[int]db.ReplyScoreEntry
	ignoredUsers    map[int64]bool
	phraseFallbacks map[string]int
	emojiScores     map[string]db.EmojiScoreEntry
	customScores    map[int64]db.EmojiScoreEntry
	contextScores   map[string]db.EmojiScoreEntry
}

func (m Monitor) loadSharedScores() (scoreContext, error) {
	var scores scoreContext
	var err error
	scores.ignoredUsers, err = db.LoadIgnoredUserIDs(m.db)
	if err != nil {
		return scoreContext{}, err
	}
	scores.phraseFallbacks, err = db.LoadPhraseFallbacks(m.db)
	if err != nil {
		return scoreContext{}, err
	}
	scores.emojiScores, err = db.LoadEmojiScoreEntries(m.db)
	if err != nil {
		return scoreContext{}, err
	}
	scores.customScores, err = db.LoadCustomEmojiScores(m.db)
	return scores, err
}

func (m Monitor) loadScoreContextForParent(chatID int64, parentID int, trace *ratingTrace) (scoreContext, error) {
	scores, err := m.loadSharedScores()
	if err != nil {
		return scoreContext{}, err
	}
	return m.parentScores(scores, chatID, parentID, trace)
}

func (m Monitor) parentScores(scores scoreContext, chatID int64, parentID int, trace *ratingTrace) (scoreContext, error) {
	scores.trace = trace
	var err error
	scores.replyScores, err = db.LoadParentReplyEntries(m.db, chatID, parentID)
	if err != nil {
		return scoreContext{}, err
	}
	scores.contextScores, err = db.GetReactionContextScoresForParent(m.db, chatID, parentID)
	return scores, err
}

func isClassifiableReply(reply, parent db.Message) bool {
	if parent.UserID != 0 && reply.UserID == parent.UserID {
		return false
	}
	body := strings.TrimSpace(reply.Body)
	return body != "" && !strings.HasPrefix(body, "/")
}

// API failures leave the score uncached so the next pass can retry.
func (m Monitor) ensureClassified(ctx context.Context, msg db.Message, reactions []db.Reaction, replies []db.Message, scores *scoreContext) {
	if m.classifier == nil {
		return
	}
	seenCustom := make(map[int64]bool)
	seen := make(map[string]bool)
	for _, r := range reactions {
		if scores.ignoredUsers[r.UserID] {
			continue
		}
		if id := r.DocumentID; id != 0 {
			if _, ok := scores.customScores[id]; !ok && !seenCustom[id] {
				seenCustom[id] = true
				m.classifyCustomEmoji(ctx, r, scores)
			}
			continue
		}
		norm := helpers.NormalizeEmoji(r.Emoticon)
		if norm == "" || norm == "👤" || seen[norm] {
			continue
		}
		seen[norm] = true
		m.classifyStandardEmoji(ctx, msg, norm, scores)
	}
	m.classifyUncachedReplies(ctx, msg, replies, scores)
}

func (m Monitor) classifyStandardEmoji(ctx context.Context, msg db.Message, norm string, scores *scoreContext) {
	if helpers.IsContextDependentEmoji(norm) {
		if _, ok := scores.contextScores[norm]; !ok && strings.TrimSpace(msg.Body) != "" {
			m.classifyContextualReaction(ctx, msg, norm, scores)
		}
		return
	}
	if _, ok := scores.emojiScores[norm]; ok {
		return
	}
	if _, err := helpers.ReactionPositivity(norm); err != nil {
		m.classifyUnknownEmoji(ctx, norm, scores)
	}
}

func (m Monitor) classifyCustomEmoji(ctx context.Context, r db.Reaction, scores *scoreContext) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	alt := helpers.NormalizeEmoji(r.Emoticon)
	var image []byte
	var mime string
	if m.bot != nil {
		previewAlt, data, contentType, err := m.bot.GetCustomEmojiPreview(ctx, r.DocumentID)
		if err != nil {
			m.logger.Warnw("getting custom emoji preview failed", "document", r.DocumentID, "error", err)
		}
		if previewAlt != "" {
			alt = helpers.NormalizeEmoji(previewAlt)
		}
		image, mime = data, contentType
	}
	if len(image) == 0 && (alt == "" || alt == "👤") {
		return
	}
	score, reason, err := m.classifier.ScoreCustomEmoji(ctx, alt, image, mime)
	if err != nil {
		m.logger.Warnw("custom emoji classification failed", "document", r.DocumentID, "error", err)
		return
	}
	if err := db.SaveCustomEmojiScore(m.db, r.DocumentID, alt, score, reason, "model"); err != nil {
		m.logger.Warnw("saving custom emoji score failed", "document", r.DocumentID, "error", err)
	}
	scores.customScores[r.DocumentID] = db.EmojiScoreEntry{Score: score, Reason: reason, Source: "model"}
}

func (m Monitor) classifyContextualReaction(ctx context.Context, msg db.Message, norm string, scores *scoreContext) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	input := classifier.ReactionContextInput{
		ParentBody:  msg.Body,
		ParentPhoto: msg.WithPhoto,
		ParentFwd:   msg.FwdFromChannel != 0 || msg.FwdFromUser != 0,
		Emoticon:    norm,
	}
	score, reason, err := m.classifier.ScoreContextualReaction(ctx, input)
	if err != nil {
		m.logger.Warnw("contextual reaction classification failed", "message", msg.ID, "emoji", norm, "error", err)
		return
	}
	if err := db.SaveReactionContextScore(m.db, msg.ChatID, msg.ID, norm, score, reason, m.classifier.Model()); err != nil {
		m.logger.Warnw("saving contextual reaction score failed", "message", msg.ID, "emoji", norm, "error", err)
	}
	if scores.contextScores == nil {
		scores.contextScores = make(map[string]db.EmojiScoreEntry)
	}
	scores.contextScores[norm] = db.EmojiScoreEntry{Score: score, Reason: reason, Source: "context"}
}

func (m Monitor) classifyUnknownEmoji(ctx context.Context, norm string, scores *scoreContext) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	score, err := m.classifier.ScoreEmoji(ctx, norm)
	if err != nil {
		m.logger.Warnw("emoji classification failed, using fallback", "emoji", norm, "error", err)
		return
	}
	if err := db.SaveEmojiScore(m.db, norm, score, "model"); err != nil {
		m.logger.Warnw("saving emoji score failed", "emoji", norm, "error", err)
	}
	scores.emojiScores[norm] = db.EmojiScoreEntry{Score: score, Source: "model"}
}

func (m Monitor) classifyUncachedReplies(ctx context.Context, msg db.Message, replies []db.Message, scores *scoreContext) {
	var pairs []db.ReplyPair
	for _, reply := range replies {
		if scores.ignoredUsers[reply.UserID] || !isClassifiableReply(reply, msg) {
			continue
		}
		if scores.replyScores[reply.ID].PromptVersion >= classifier.CurrentReplyPromptVersion {
			continue
		}
		pair := db.ReplyPair{
			ChatID: msg.ChatID, ParentID: msg.ID, ReplyID: reply.ID,
			ParentBody:  msg.Body,
			ParentPhoto: msg.WithPhoto,
			ParentFwd:   msg.FwdFromChannel != 0 || msg.FwdFromUser != 0,
			ReplyBody:   reply.Body,
		}
		pairs = append(pairs, pair)
	}
	if len(pairs) == 0 {
		return
	}

	rows, err := m.scoreReplyPairs(ctx, pairs, 30*time.Second)
	if err != nil {
		m.logger.Warnw("reply classification failed, using fallback",
			"chat", msg.ChatID, "message", msg.ID, "count", len(pairs), "error", err)
		return
	}

	for _, row := range rows {
		scores.replyScores[row.MessageID] = db.ReplyScoreEntry{
			Score: row.Score, Label: row.Label, Confidence: row.Confidence, Reason: row.Reason,
			Model: row.Model, PromptVersion: row.PromptVersion,
		}
	}
	if err := db.SaveReplyScores(m.db, rows); err != nil {
		m.logger.Warnw("saving reply scores failed", "chat", msg.ChatID, "message", msg.ID, "error", err)
	}
}

type BackfillProgress struct {
	Scored, Remaining int64
	RatePerMin        float64
	ETASeconds        int64
}

func replyProgress(scored, remaining, processed int64, elapsed time.Duration) BackfillProgress {
	p := BackfillProgress{Scored: scored, Remaining: remaining}
	if processed > 0 && elapsed > 0 {
		p.RatePerMin = float64(processed) / elapsed.Minutes()
		p.ETASeconds = int64(math.Ceil(float64(remaining) * 60 / p.RatePerMin))
	}
	return p
}

func backfillChatIDs(chats []db.Chat) []int64 {
	ids := make([]int64, len(chats))
	for i, chat := range chats {
		ids[i] = chat.ID
	}
	return ids
}

func (m Monitor) classifyBackfillLoop(ctx context.Context, ids []int64, liveLimited *atomic.Bool, report func(BackfillProgress)) error {
	started := time.Now()
	var lastRefresh time.Time
	var scored, remaining, processed int64
	cursors := make([]int, len(ids))
	complete := false
	workers := replyBackfillMaxWorkers
	cleanWaves := 0
	for {
		// Live scoring and history recovery can both change the backlog.
		refresh := time.Since(lastRefresh) >= time.Minute || (!complete && remaining == 0)
		if refresh {
			var err error
			scored, remaining, err = db.CountReplyBackfill(m.db, ids, classifier.CurrentReplyPromptVersion)
			if err != nil {
				return err
			}
			resetReplyCursors(cursors, remaining)
		}

		p := replyProgress(scored, remaining, processed, time.Since(started))
		if report != nil {
			report(p)
		}
		if refresh {
			m.logReplyBackfill(p, lastRefresh.IsZero(), complete)
			lastRefresh = time.Now()
		}
		complete = remaining == 0

		var n int64
		var backoff time.Duration
		if !complete {
			n, backoff = m.backfillReplyPass(ctx, ids, cursors, workers, liveLimited)
		}
		workers, cleanWaves = adjustBackfillWorkers(workers, cleanWaves, n, backoff)
		processed += n
		scored += n
		remaining = max(0, remaining-n)
		if err := waitReplyBackfill(ctx, replyBackfillDelay(n, remaining, backoff)); err != nil {
			return err
		}
	}
}

const (
	replyBatchInterval      = 250 * time.Millisecond
	replyBackfillBatchSize  = classifier.DefaultBatchSize
	replyBackfillMaxWorkers = 4
	replyBackfillRampWaves  = 10
)

func adjustBackfillWorkers(workers, cleanWaves int, processed int64, backoff time.Duration) (int, int) {
	if backoff > 0 {
		return max(1, workers/2), 0
	}
	if processed == 0 {
		return workers, cleanWaves
	}
	cleanWaves++
	if cleanWaves >= replyBackfillRampWaves && workers < replyBackfillMaxWorkers {
		return workers + 1, 0
	}
	return workers, cleanWaves
}

func replyBackfillDelay(n, remaining int64, backoff time.Duration) time.Duration {
	switch {
	case backoff > 0:
		return backoff
	case n == 0:
		return time.Minute
	case remaining == 0:
		return 0
	default:
		return replyBatchInterval
	}
}

func waitReplyBackfill(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

func (m Monitor) logReplyBackfill(p BackfillProgress, initial, wasComplete bool) {
	total := p.Scored + p.Remaining
	if initial {
		m.logger.Infow("reply backfill started", "scored", p.Scored, "remaining", p.Remaining, "total", total)
	}
	if p.Remaining == 0 && !wasComplete {
		m.logger.Infow("reply backfill complete", "scored", p.Scored, "remaining", p.Remaining)
	} else if !initial && p.Remaining > 0 {
		pct := 100 * float64(p.Scored) / float64(total)
		m.logger.Infow("reply backfill progress", "scored", p.Scored, "remaining", p.Remaining,
			"pct", pct, "rate_per_min", p.RatePerMin, "eta", time.Duration(p.ETASeconds)*time.Second)
	}
}

func resetReplyCursors(cursors []int, remaining int64) {
	for i, cursor := range cursors {
		if cursor < 0 || remaining == 0 {
			cursors[i] = 0
		}
	}
}

func (m Monitor) backfillReplyPass(ctx context.Context, ids []int64, cursors []int, workers int, liveLimited *atomic.Bool) (int64, time.Duration) {
	var processed int64
	var nextBatch time.Time
	for i, id := range ids {
		if cursors[i] < 0 {
			continue
		}
		if waitReplyBackfill(ctx, time.Until(nextBatch)) != nil || liveLimited.Load() {
			break
		}
		n, next, err := m.backfillReplyWave(ctx, id, replyBackfillBatchSize, workers, cursors[i])
		if n > 0 {
			processed += n
			nextBatch = time.Now().Add(replyBatchInterval)
		}
		if next != 0 {
			cursors[i] = next
		}
		if err != nil {
			var rl *classifier.RateLimitError
			if errors.As(err, &rl) {
				delay := max(rl.RetryAfter, 15*time.Second)
				m.logger.Warnw("reply backfill rate limited", "chat", id, "workers", workers, "retry_after", delay, "error", err)
				return processed, delay
			}
			m.logger.Warnw("reply score backfill batch failed", "chat", id, "error", err)
			continue
		}
	}
	return processed, 0
}

func (m Monitor) scoreReplyPairs(ctx context.Context, pairs []db.ReplyPair, timeout time.Duration) ([]db.ReplyScore, error) {
	inputs := make([]classifier.ReplyInput, len(pairs))
	for i, p := range pairs {
		inputs[i] = classifier.ReplyInput{
			ID: p.ReplyID, ParentBody: p.ParentBody, ParentPhoto: p.ParentPhoto,
			ParentFwd: p.ParentFwd, ReplyBody: p.ReplyBody,
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	classified, err := m.classifier.ScoreReplies(callCtx, inputs)
	cancel()
	if errors.Is(err, classifier.ErrInvalidResponse) {
		if len(pairs) == 1 {
			p := pairs[0]
			m.logger.Warnw("classifier refused reply", "chat", p.ChatID, "message", p.ReplyID, "error", err)
			return []db.ReplyScore{{
				ChatID: p.ChatID, MessageID: p.ReplyID, ParentID: p.ParentID,
				Model: "refused", PromptVersion: classifier.CurrentReplyPromptVersion,
			}}, nil
		}
		mid := len(pairs) / 2
		left, err := m.scoreReplyPairs(ctx, pairs[:mid], timeout)
		if err != nil {
			return nil, err
		}
		right, err := m.scoreReplyPairs(ctx, pairs[mid:], timeout)
		if err != nil {
			return nil, err
		}
		return append(left, right...), nil
	}
	if err != nil {
		return nil, err
	}

	rows := make([]db.ReplyScore, len(pairs))
	for i, p := range pairs {
		verdict := classified[p.ReplyID]
		rows[i] = db.ReplyScore{
			ChatID: p.ChatID, MessageID: p.ReplyID, ParentID: p.ParentID,
			Score: verdict.Score, Label: verdict.Label, Confidence: verdict.Confidence, Reason: verdict.Reason,
			Model: m.classifier.Model(), PromptVersion: classifier.CurrentReplyPromptVersion,
			Phrase: helpers.NormalizeShortPhrase(p.ReplyBody),
		}
	}
	return rows, nil
}

// A negative next cursor parks an exhausted chat until the next refresh.
func (m Monitor) backfillReplyBatch(ctx context.Context, chatID int64, limit, beforeID int) (int64, int, error) {
	return m.backfillReplyWave(ctx, chatID, limit, 1, beforeID)
}

type replyChunkResult struct {
	rows []db.ReplyScore
	err  error
}

func (m Monitor) backfillReplyWave(ctx context.Context, chatID int64, batchSize, workers, beforeID int) (int64, int, error) {
	batchSize = max(batchSize, 1)
	workers = max(workers, 1)
	pairs, err := db.UnscoredReplies(m.db, chatID, batchSize*workers, beforeID, classifier.CurrentReplyPromptVersion)
	if err != nil || len(pairs) == 0 {
		return 0, -1, err
	}

	chunks := slices.Collect(slices.Chunk(pairs, batchSize))
	results := m.scoreReplyChunks(ctx, chunks)
	rows, nextCursor, waveErr := collectWaveResults(chunks, results, beforeID)
	if err := m.persistBackfillRows(chatID, rows); err != nil {
		return 0, beforeID, err
	}
	if waveErr != nil {
		return int64(len(rows)), nextCursor, errors.Errorf("scoring backfill replies: %w", waveErr)
	}
	return int64(len(rows)), nextCursor, nil
}

func (m Monitor) scoreReplyChunks(ctx context.Context, chunks [][]db.ReplyPair) []replyChunkResult {
	results := make([]replyChunkResult, len(chunks))
	if len(chunks) == 1 {
		results[0].rows, results[0].err = m.scoreReplyPairs(ctx, chunks[0], 60*time.Second)
		return results
	}
	var wg sync.WaitGroup
	for i, chunk := range chunks {
		wg.Go(func() {
			results[i].rows, results[i].err = m.scoreReplyPairs(ctx, chunk, 60*time.Second)
		})
	}
	wg.Wait()
	return results
}

func collectWaveResults(chunks [][]db.ReplyPair, results []replyChunkResult, beforeID int) ([]db.ReplyScore, int, error) {
	var rows []db.ReplyScore
	var waveErr error
	var rateLimit *classifier.RateLimitError
	nextCursor := beforeID
	contiguous := true
	for i, res := range results {
		if res.err != nil {
			contiguous = false
			rateLimit, waveErr = mergeWaveError(rateLimit, waveErr, res.err)
			continue
		}
		rows = append(rows, res.rows...)
		if contiguous {
			nextCursor = chunks[i][len(chunks[i])-1].ReplyID
		}
	}
	if rateLimit != nil {
		waveErr = rateLimit
	}
	return rows, nextCursor, waveErr
}

func mergeWaveError(rateLimit *classifier.RateLimitError, waveErr, err error) (*classifier.RateLimitError, error) {
	var rl *classifier.RateLimitError
	if errors.As(err, &rl) {
		if rateLimit == nil || rl.RetryAfter > rateLimit.RetryAfter {
			return rl, waveErr
		}
		return rateLimit, waveErr
	}
	if waveErr == nil {
		waveErr = err
	}
	return rateLimit, waveErr
}

func (m Monitor) persistBackfillRows(chatID int64, rows []db.ReplyScore) error {
	if len(rows) == 0 {
		return nil
	}
	if err := db.SaveReplyScores(m.db, rows); err != nil {
		return err
	}
	var parentIDs []int
	for _, row := range rows {
		if !slices.Contains(parentIDs, row.ParentID) {
			parentIDs = append(parentIDs, row.ParentID)
		}
	}
	if err := m.RerateParents(chatID, parentIDs); err != nil {
		m.logger.Warnw("rerating backfilled parents failed", "chat", chatID, "error", err)
	}
	return nil
}
