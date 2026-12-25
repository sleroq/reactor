package monitor

import (
	"context"
	"math"
	"strings"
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
	ScoreReplies(ctx context.Context, inputs []classifier.ReplyInput) (map[int]int, error)
	ScoreEmoji(ctx context.Context, emoticon string) (int, error)
	ScoreCustomEmoji(ctx context.Context, alt string, image []byte, mimeType string) (int, string, error)
	ScoreContextualReaction(ctx context.Context, in classifier.ReactionContextInput) (int, string, error)
}

type scoreContext struct {
	observe         func(db.Reaction, int)
	trace           *ratingTrace
	replyScores     map[int]int
	phraseFallbacks map[string]int
	emojiScores     map[string]db.EmojiScoreEntry
	customScores    map[int64]db.EmojiScoreEntry
	contextScores   map[string]db.EmojiScoreEntry
}

func (m Monitor) loadSharedScores() (scoreContext, error) {
	var scores scoreContext
	var err error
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
	var models map[int]string
	if trace != nil {
		models = trace.models
	}
	var err error
	scores.replyScores, err = db.LoadParentReplyScores(m.db, chatID, parentID, models)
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
		if isPaid(r) {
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
		if !isClassifiableReply(reply, msg) {
			continue
		}
		if _, ok := scores.replyScores[reply.ID]; ok {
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
		scores.replyScores[row.MessageID] = row.Score
		if scores.trace != nil {
			scores.trace.models[row.MessageID] = row.Model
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
	for {
		// Live scoring and history recovery can both change the backlog.
		refresh := time.Since(lastRefresh) >= time.Minute || (!complete && remaining == 0)
		if refresh {
			var err error
			scored, remaining, err = db.CountReplyBackfill(m.db, ids)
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
		if !complete {
			n = m.backfillReplyPass(ctx, ids, cursors, liveLimited)
		}
		processed += n
		scored += n
		remaining = max(0, remaining-n)
		if err := waitReplyBackfill(ctx, n, remaining); err != nil {
			return err
		}
	}
}

func waitReplyBackfill(ctx context.Context, n, remaining int64) error {
	delay := time.Minute
	if n > 0 {
		if remaining == 0 {
			return nil
		}
		delay = 2 * time.Second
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

func (m Monitor) backfillReplyPass(ctx context.Context, ids []int64, cursors []int, liveLimited *atomic.Bool) int64 {
	var processed int64
	for i, id := range ids {
		if ctx.Err() != nil || liveLimited.Load() {
			break
		}
		if cursors[i] < 0 {
			continue
		}
		n, next, err := m.backfillReplyBatch(ctx, id, 10, cursors[i])
		if err != nil {
			m.logger.Warnw("reply score backfill batch failed", "chat", id, "error", err)
			continue
		}
		cursors[i] = next
		processed += n
	}
	return processed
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
			return []db.ReplyScore{{ChatID: p.ChatID, MessageID: p.ReplyID, ParentID: p.ParentID, Model: "refused"}}, nil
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
		rows[i] = db.ReplyScore{
			ChatID: p.ChatID, MessageID: p.ReplyID, ParentID: p.ParentID,
			Score: classified[p.ReplyID], Model: m.classifier.Model(),
			Phrase: helpers.NormalizeShortPhrase(p.ReplyBody),
		}
	}
	return rows, nil
}

// A negative next cursor parks an exhausted chat until the next refresh.
func (m Monitor) backfillReplyBatch(ctx context.Context, chatID int64, limit, beforeID int) (int64, int, error) {
	pairs, err := db.UnscoredReplies(m.db, chatID, limit, beforeID)
	if err != nil || len(pairs) == 0 {
		return 0, -1, err
	}

	rows, err := m.scoreReplyPairs(ctx, pairs, 45*time.Second)
	if err != nil {
		return 0, 0, errors.Errorf("scoring backfill replies: %w", err)
	}
	if err := db.SaveReplyScores(m.db, rows); err != nil {
		return 0, 0, err
	}
	return int64(len(rows)), pairs[len(pairs)-1].ReplyID, nil
}
