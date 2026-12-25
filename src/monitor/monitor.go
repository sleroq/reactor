package monitor

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
	"github.com/sleroq/reactor/src/helpers"
	"go.uber.org/zap"
)

type Thresholds struct {
	Text                int
	Photo               int
	Forward             int
	TextMax             int
	PhotoMax            int
	ForwardMax          int
	TextIncreasePercent int
}
type Chats struct {
	Sources      []tg.InputPeerChannel
	Destinations []tg.InputPeerClass
}

// telegramClient is the subset of Telegram operations required to monitor chats.
type telegramClient interface {
	ForwardMessages(context.Context, db.Chat, tg.InputPeerClass, []db.Message, []int64, bool) ([]int, error)
	GetHistory(context.Context, db.Chat, db.HistoryPage) ([]tg.MessageClass, error)
	GetCustomEmoji(context.Context, []int64) (map[int64]string, error)
	GetCustomEmojiPreview(context.Context, int64) (string, []byte, string, error)
	GetMessages(context.Context, int64, int64, []int) ([]tg.MessageClass, error)
	GetMessageText(context.Context, tg.InputChannel, int) (string, error)
	GetMessagesReactions(context.Context, db.Chat, []db.Message) ([]*tg.UpdateMessageReactions, error)
	GetReactionsList(context.Context, db.Message, int64) (*tg.MessagesMessageReactionsList, error)
}

type Options struct {
	Thresholds             Thresholds
	ThresholdHistoryWindow time.Duration
	ThresholdMaturityAge   time.Duration
	TargetForwardsPerDay   int
	Chats                  Chats
	NarrowRange            time.Duration
	WideRange              time.Duration
	NarrowFrequency        time.Duration
	WideFrequency          time.Duration
	Recover                bool
	Classifier             Classifier
	ClassifierBackfill     bool
}

type Monitor struct {
	db                  *sql.DB
	bot                 telegramClient
	classifier          Classifier
	classifierLiveSince int64
	options             Options
	thresholdsMu        *sync.Mutex
	thresholdsCache     map[int64]cachedThresholds
	logger              *zap.SugaredLogger
}

const thresholdCacheDuration = time.Hour

type messageCategory int

const (
	textCategory messageCategory = iota
	photoCategory
	forwardCategory
)

type cachedThresholds struct {
	values    map[messageCategory]int
	expiresAt time.Time
}

var stopWordPattern = regexp.MustCompile(`(?i)(мяу)`)

func New(options Options, db *sql.DB, bot telegramClient, parentLogger *zap.SugaredLogger) *Monitor {
	logger := parentLogger.Named("monitor")
	return &Monitor{
		db:              db,
		bot:             bot,
		classifier:      options.Classifier,
		options:         options,
		thresholdsMu:    &sync.Mutex{},
		thresholdsCache: make(map[int64]cachedThresholds),
		logger:          logger,
	}
}

func (m Monitor) UpdateMessage(ctx context.Context, chat tg.InputChannel, msg db.Message) (db.Message, error) {
	newText, err := m.bot.GetMessageText(ctx, chat, msg.ID)
	if err != nil {
		return db.Message{}, errors.Errorf("getting new message text: %w", err)
	}

	if msg.Body != newText {
		fmt.Println("message text is different, updating message")
		msg.Body = newText
		err = db.UpdateMessageBody(m.db, msg)
		if err != nil {
			return db.Message{}, errors.Errorf("updating message body with new one: %w", err)
		}
	}

	return msg, nil
}

func (m Monitor) syncReactions(ctx context.Context, update tg.MessageReactions, msg db.Message, accessHash int64) ([]db.Reaction, []db.Reaction, error) {
	old, err := db.GetSavedReactions(m.db, msg.ChatID, msg.ID)
	if err != nil {
		return nil, nil, errors.Errorf("getting saved reactions: %w", err)
	}
	reactions, err := m.reactionSnapshot(ctx, update, msg, accessHash)
	if err != nil {
		return nil, nil, err
	}
	if err := db.SyncPeerReactions(m.db, old, reactions); err != nil {
		return nil, nil, errors.Errorf("syncing reactions: %w", err)
	}
	return reactions, old, nil
}

func (m Monitor) reactionSnapshot(ctx context.Context, update tg.MessageReactions, msg db.Message, accessHash int64) ([]db.Reaction, error) {
	// Paid counts measure Stars, not the number of peers returned by the list RPC.
	totalReactions, stars := 0, 0
	for _, result := range update.Results {
		if _, paid := result.Reaction.(*tg.ReactionPaid); paid {
			stars += result.Count
		} else {
			totalReactions += result.Count
		}
	}
	peers := update.RecentReactions
	recentFree := 0
	for _, peer := range peers {
		if _, paid := peer.Reaction.(*tg.ReactionPaid); !paid {
			recentFree++
		}
	}
	if recentFree != totalReactions {
		list, err := m.bot.GetReactionsList(ctx, msg, accessHash)
		if err != nil {
			return nil, errors.Errorf("getting reactions list: %w", err)
		}
		peers = list.Reactions
	}
	paid, err := paidReactions(update.TopReactors, stars, msg)
	if err != nil {
		return nil, err
	}
	if len(paid) > 0 {
		peers = slices.DeleteFunc(slices.Clone(peers), func(peer tg.MessagePeerReaction) bool {
			_, ok := peer.Reaction.(*tg.ReactionPaid)
			return ok
		})
	}
	reactions, err := m.asReactions(ctx, peers, msg)
	if err != nil {
		return nil, err
	}
	return append(paid, reactions...), nil
}

func paidReactions(top []tg.MessageReactor, stars int, msg db.Message) ([]db.Reaction, error) {
	var paid []db.Reaction
	add := func(id int64, count int) {
		// The leaderboard has no reaction timestamps. Use a stable date across syncs.
		reaction := db.Reaction{
			ChatID: msg.ChatID, MessageID: msg.ID, SentDate: msg.SentDate,
			UserID: id, Emoticon: helpers.PaidReactionEmoticon, PaidStars: count,
		}
		paid = append(paid, reaction)
	}
	for i, r := range top {
		if r.Count <= 0 {
			continue
		}
		id := -1_000_000_000_001 - int64(i)
		if r.PeerID != nil {
			var err error
			id, err = db.SignedPeerID(r.PeerID)
			if err != nil {
				return nil, errors.Errorf("identifying paid reactor: %w", err)
			}
		}
		add(id, r.Count)
		stars -= r.Count
	}
	if stars > 0 {
		add(-1_000_000_000_999, stars)
	}
	return paid, nil
}

func (m Monitor) asReactions(ctx context.Context, tgReactions []tg.MessagePeerReaction, msg db.Message) ([]db.Reaction, error) {
	documentIDs := make([]int64, 0)
	for _, reaction := range tgReactions {
		if custom, ok := reaction.Reaction.(*tg.ReactionCustomEmoji); ok {
			documentIDs = append(documentIDs, custom.DocumentID)
		}
	}

	var customEmoji map[int64]string
	if len(documentIDs) > 0 {
		var err error
		customEmoji, err = m.bot.GetCustomEmoji(ctx, documentIDs)
		if err != nil {
			return nil, errors.Errorf("getting custom emoji: %w", err)
		}
	}

	reactions, err := helpers.AsReactions(tgReactions, customEmoji, msg.ChatID, msg.ID)
	if err != nil {
		return nil, errors.Errorf("converting reaction: %w", err)
	}
	return reactions, nil
}

type RatingBreakdown = db.RatingBreakdown

func (m Monitor) rateMessage(ctx context.Context, reactions []db.Reaction, msg db.Message) (liveRating, error) {
	return m.rateWithTrace(ctx, reactions, msg, nil)
}

func (m Monitor) rateWithTrace(ctx context.Context, reactions []db.Reaction, msg db.Message, trace *ratingTrace) (liveRating, error) {
	replies, err := db.GetReplies(m.db, msg.ChatID, msg.ID)
	if err != nil {
		return liveRating{}, errors.Errorf("getting replies from database: %w", err)
	}
	scores, err := m.loadScoreContextForParent(msg.ChatID, msg.ID, trace)
	if err != nil {
		return liveRating{}, errors.Errorf("loading cached scores: %w", err)
	}
	m.ensureClassified(ctx, msg, reactions, replies, &scores)
	result := liveRating{scores: scores}
	if !msg.Forwarded && trace == nil {
		scores.observe = result.observe
	}
	result.RatingBreakdown = rateMessageBreakdown(reactions, replies, msg, time.Time{}, scores)
	result.replies = replies
	return result, nil
}

func rateMessageBreakdown(reactions []db.Reaction, replies []db.Message, msg db.Message, cutoff time.Time, scores scoreContext) RatingBreakdown {
	var result RatingBreakdown
	usersReactions := countReactions(reactions, cutoff, scores, &result)
	replyScoresByUser, stopWordCount := strongestReplies(replies, msg, cutoff, scores)
	for userID, pts := range replyScoresByUser {
		if pts > 0 {
			result.PositiveReplies++
		} else {
			result.NegativeReplies++
		}
		delta := pts
		previous, reacted := usersReactions[userID]
		if reacted {
			var target int
			if pts > 0 {
				// A positive reply must not downgrade a paid reaction to the free cap.
				target = max(previous, min(10, max(previous, pts)+2))
			} else {
				target = max(-10, min(previous-2, pts-2))
			}
			delta = target - previous
		}
		result.RepliesPos += max(0, delta)
		result.RepliesNeg += min(0, delta)
		if scores.trace != nil {
			scores.trace.addReply(userID, delta, previous, reacted)
		}
	}

	result.RepliesBonus = result.RepliesPos + result.RepliesNeg
	result.StopWordPenalty = stopWordCount * -10
	if scores.trace != nil {
		scores.trace.StopWordCount = stopWordCount
		scores.trace.StopWordPenalty = result.StopWordPenalty
	}
	result.Score = result.ReactionsPos + result.ReactionsNeg + result.RepliesBonus + result.StopWordPenalty
	return result
}

func countReactions(reactions []db.Reaction, cutoff time.Time, scores scoreContext, result *RatingBreakdown) map[int64]int {
	addReaction := func(reaction db.Reaction, points int) {
		if scores.observe != nil && !isPaid(reaction) {
			scores.observe(reaction, points)
		}
		result.ReactionsPos += max(0, points)
		result.ReactionsNeg += min(0, points)
		result.PaidStars += reaction.PaidStars
		switch {
		case points <= critiqueMax:
			result.CritiqueNeg += points
		case points <= sympathyMax:
			result.SympathyNeg += points
		}
	}
	return scoreReactions(reactions, cutoff, scores, addReaction)
}

const (
	critiqueMax = -6
	sympathyMax = -2
)

func scoreReactions(reactions []db.Reaction, cutoff time.Time, scores scoreContext, vote func(db.Reaction, int)) map[int64]int {
	usersReactions := make(map[int64]int)
	// Count at most one reaction per user, preferring Stars regardless of row order.
	for _, paid := range []bool{true, false} {
		for _, reaction := range reactions {
			if isPaid(reaction) != paid || (!cutoff.IsZero() && reaction.SentDate.After(cutoff)) {
				continue
			}
			if _, ok := usersReactions[reaction.UserID]; ok {
				continue
			}
			entry := reactionPoints(reaction, scores)
			if scores.trace != nil {
				scores.trace.addReaction(reaction, entry)
			}
			usersReactions[reaction.UserID] = entry.Score
			vote(reaction, entry.Score)
		}
	}

	return usersReactions
}

func strongestReplies(replies []db.Message, msg db.Message, cutoff time.Time, scores scoreContext) (map[int64]int, int) {
	stopWordCount := countStopWords(msg.Body)
	replyScoresByUser := make(map[int64]int)
	for _, reply := range replies {
		if !cutoff.IsZero() && reply.SentDate.After(cutoff) {
			continue
		}
		if reply.UserID == msg.UserID {
			stopWordCount += countStopWords(reply.Body)
		}
		pts, source := resolveReplyPoints(reply, msg, scores)
		if pts == 0 {
			if scores.trace != nil {
				scores.trace.ignore(reply, msg)
			}
			continue
		}
		if prev, ok := replyScoresByUser[reply.UserID]; !ok || absInt(pts) >= absInt(prev) {
			replyScoresByUser[reply.UserID] = pts
			if scores.trace != nil {
				scores.trace.selectReply(reply, pts, source)
			}
		}
	}

	return replyScoresByUser, stopWordCount
}

func resolveReplyPoints(reply, parent db.Message, scores scoreContext) (int, string) {
	if !isClassifiableReply(reply, parent) {
		return 0, ""
	}
	if cached, ok := scores.replyScores[reply.ID]; ok {
		return cached, "model"
	}
	if phrase := helpers.NormalizeShortPhrase(reply.Body); phrase != "" {
		if fallback, ok := scores.phraseFallbacks[phrase]; ok {
			return fallback, "phrase"
		}
	}
	if helpers.IsPositiveReply(reply.Body) {
		return 8, "regex"
	}
	return 0, ""
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func isPaid(r db.Reaction) bool {
	return r.PaidStars > 0 || r.Emoticon == helpers.PaidReactionEmoticon
}

func reactionPoints(r db.Reaction, scores scoreContext) db.EmojiScoreEntry {
	if isPaid(r) {
		return db.EmojiScoreEntry{Score: helpers.PaidReactionPoints(r.PaidStars), Source: "paid"}
	}
	if r.DocumentID != 0 {
		if entry, ok := scores.customScores[r.DocumentID]; ok {
			entry.Source = "custom " + entry.Source
			return entry
		}
	}
	norm := helpers.NormalizeEmoji(r.Emoticon)
	if helpers.IsContextDependentEmoji(norm) {
		if entry, ok := scores.contextScores[norm]; ok {
			return entry
		}
	}
	if points, err := helpers.ReactionPositivity(norm); err == nil {
		return db.EmojiScoreEntry{Score: points, Source: "table"}
	}
	if entry, ok := scores.emojiScores[norm]; ok {
		return entry
	}
	return db.EmojiScoreEntry{Score: 1, Source: "fallback"}
}

func countStopWords(text string) int {
	count := 0
	for word := range strings.SplitSeq(text, " ") {
		if stopWordPattern.MatchString(word) {
			count++
		}
	}
	return count
}

func (c messageCategory) String() string {
	return [...]string{"text", "photo", "forward"}[c]
}

func categoryOf(msg db.Message) messageCategory {
	if msg.FwdFromChannel != 0 || msg.FwdFromUser != 0 {
		return forwardCategory
	}
	if msg.WithPhoto {
		return photoCategory
	}
	return textCategory
}

func (m Monitor) dynamicThresholds(chatID int64, now time.Time) (map[messageCategory]int, error) {
	m.thresholdsMu.Lock()
	defer m.thresholdsMu.Unlock()

	if cached, ok := m.thresholdsCache[chatID]; ok && now.Before(cached.expiresAt) {
		return cached.values, nil
	}

	startWindow := now.Add(-m.options.ThresholdHistoryWindow - m.options.ThresholdMaturityAge)
	endWindow := now.Add(-m.options.ThresholdMaturityAge)
	messages, err := db.GetMessagesBetween(m.db, chatID, startWindow, endWindow)
	if err != nil {
		return nil, errors.Errorf("getting mature messages: %w", err)
	}
	inputs, err := m.loadRatingInputsBetween(chatID, startWindow, endWindow)
	if err != nil {
		return nil, err
	}
	samples := make([]matureSample, 0, len(messages))
	for _, msg := range messages {
		samples = append(samples, inputs.mature(msg, m.options.ThresholdMaturityAge))
	}
	thresholds := m.calculateThresholds(samples)
	if err := db.SaveThresholds(m.db, chatID, now, thresholds.sample(len(samples)), false); err != nil {
		return nil, errors.Errorf("saving thresholds: %w", err)
	}
	m.thresholdsCache[chatID] = cachedThresholds{values: thresholds, expiresAt: now.Add(thresholdCacheDuration)}
	m.logger.Infow("calculated dynamic thresholds",
		"chat_id", chatID,
		"samples", len(messages),
		"text", thresholds[textCategory],
		"photo", thresholds[photoCategory],
		"forward", thresholds[forwardCategory],
	)
	return thresholds, nil
}

func (m Monitor) loadRatingInputsBetween(chatID int64, startWindow, endWindow time.Time) (ratingInputs, error) {
	reactions, err := db.GetReactionsForMessagesBetween(m.db, chatID, startWindow, endWindow)
	if err != nil {
		return ratingInputs{}, errors.Errorf("getting reactions for mature messages: %w", err)
	}
	replies, err := db.GetRepliesForMessagesBetween(m.db, chatID, startWindow, endWindow)
	if err != nil {
		return ratingInputs{}, errors.Errorf("getting replies for mature messages: %w", err)
	}
	scores, err := m.loadSharedScores()
	if err != nil {
		return ratingInputs{}, err
	}
	scores.replyScores, err = db.GetReplyScoresForMessagesBetween(m.db, chatID, startWindow, endWindow)
	if err != nil {
		return ratingInputs{}, errors.Errorf("loading cached scores for mature messages: %w", err)
	}

	contexts, err := db.GetReactionContextScoresForMessagesBetween(m.db, chatID, startWindow, endWindow)
	if err != nil {
		return ratingInputs{}, err
	}
	return indexInputs(reactions, replies, scores, contexts), nil
}

type ratingInputs struct {
	reactions map[int][]db.Reaction
	replies   map[int][]db.Message
	scores    scoreContext
	contexts  map[int]map[string]db.EmojiScoreEntry
}

func indexInputs(reactions []db.Reaction, replies []db.Message, scores scoreContext, contexts map[int]map[string]db.EmojiScoreEntry) ratingInputs {
	reactionsByMessage := make(map[int][]db.Reaction)
	for _, reaction := range reactions {
		reactionsByMessage[reaction.MessageID] = append(reactionsByMessage[reaction.MessageID], reaction)
	}
	repliesByMessage := make(map[int][]db.Message)
	for _, reply := range replies {
		repliesByMessage[reply.ReplyTo] = append(repliesByMessage[reply.ReplyTo], reply)
	}

	return ratingInputs{reactionsByMessage, repliesByMessage, scores, contexts}
}

type matureSample struct {
	sentAt   int64
	category messageCategory
	score    int
}

func (in ratingInputs) breakdown(msg db.Message, cutoff time.Time) RatingBreakdown {
	scores := in.scores
	scores.contextScores = in.contexts[msg.ID]
	return rateMessageBreakdown(in.reactions[msg.ID], in.replies[msg.ID], msg, cutoff, scores)
}

func (in ratingInputs) mature(msg db.Message, age time.Duration) matureSample {
	r := in.breakdown(msg, msg.SentDate.Add(age))
	return matureSample{msg.SentDate.Unix(), categoryOf(msg), r.Score}
}

type thresholdValues map[messageCategory]int

func (values thresholdValues) sample(count int) db.ThresholdSample {
	return db.ThresholdSample{
		Text: values[textCategory], Photo: values[photoCategory],
		Forward: values[forwardCategory], Count: count,
	}
}

func (m Monitor) calculateThresholds(samples []matureSample) thresholdValues {
	ratings := make(map[messageCategory][]int)
	for _, sample := range samples {
		ratings[sample.category] = append(ratings[sample.category], sample.score)
	}
	targetCount := m.options.TargetForwardsPerDay * int(m.options.ThresholdHistoryWindow/(24*time.Hour))
	limits := m.options.Thresholds
	thresholds := thresholdValues{
		textCategory:    percentileThreshold(ratings[textCategory], len(samples), targetCount, limits.Text, limits.TextMax),
		photoCategory:   percentileThreshold(ratings[photoCategory], len(samples), targetCount, limits.Photo, limits.PhotoMax),
		forwardCategory: percentileThreshold(ratings[forwardCategory], len(samples), targetCount, limits.Forward, limits.ForwardMax),
	}
	thresholds[textCategory] = max(thresholds[textCategory],
		TextThresholdMinimum(thresholds[photoCategory], limits.TextIncreasePercent),
		TextThresholdMinimum(thresholds[forwardCategory], limits.TextIncreasePercent))
	return thresholds
}

func percentileThreshold(ratings []int, totalSamples, targetCount, minimum, maximum int) int {
	if len(ratings) == 0 || totalSamples <= targetCount {
		return minimum
	}

	slices.Sort(ratings)
	// Use the same percentile for every category, so their expected forwards
	// add up to the target rather than each category producing the target.
	index := (len(ratings)*(totalSamples-targetCount) + totalSamples - 1) / totalSamples
	index--
	threshold := ratings[max(index, 0)]
	return min(max(threshold, minimum), maximum)
}

// TextThresholdMinimum rounds up so the text threshold is at least increasePercent higher.
func TextThresholdMinimum(threshold, increasePercent int) int {
	return (threshold*(100+increasePercent) + 99) / 100
}

func (m Monitor) MessageRating(ctx context.Context, chatID int64, messageID int) (int, int, error) {
	return m.messageRating(ctx, chatID, messageID, nil)
}

func (m Monitor) messageReactions(ctx context.Context, chat db.Chat, msg db.Message) ([]db.Reaction, error) {
	updates, gone, err := m.reactionBatch(ctx, chat, []db.Message{msg})
	if err != nil {
		return nil, errors.Errorf("getting message reactions: %w", err)
	}
	if gone[msg.ID] {
		return nil, db.ErrMessageGone
	}
	update, ok := updates[msg.ID]
	if !ok {
		return nil, errors.Errorf("missing reaction response for %d", msg.ID)
	}
	return m.reactionSnapshot(ctx, update, msg, chat.AccessHash)
}

func (m Monitor) messageRating(ctx context.Context, chatID int64, messageID int, trace *ratingTrace) (int, int, error) {
	m.logger.Infof("calculating rating for message %d", messageID)

	msg, err := db.GetMessage(m.db, chatID, messageID)
	if err != nil {
		return 0, 0, err
	}
	chats, err := db.GetOnlySavedChats([]tg.InputPeerChannel{{ChannelID: chatID}}, m.db)
	if err != nil {
		return 0, 0, errors.Errorf("getting saved chat: %w", err)
	}
	if len(chats) == 0 {
		return 0, 0, sql.ErrNoRows
	}
	chat := chats[0]

	channel := tg.InputChannel{ChannelID: chat.ID, AccessHash: chat.AccessHash}
	msg, err = m.UpdateMessage(ctx, channel, msg)
	if err != nil {
		return 0, 0, errors.Errorf("updating message: %w", err)
	}

	reactions, err := m.messageReactions(ctx, chat, msg)
	if err != nil {
		return 0, 0, errors.Errorf("getting reaction snapshot: %w", err)
	}

	totalRating, err := m.rateWithTrace(ctx, reactions, msg, trace)
	if err != nil {
		return 0, 0, errors.Errorf("rating message: %w", err)
	}

	thresholds, err := m.dynamicThresholds(chatID, time.Now())
	if err != nil {
		return 0, 0, errors.Errorf("calculating dynamic threshold: %w", err)
	}

	category := categoryOf(msg)
	if trace != nil {
		trace.Category = category.String()
	}
	return totalRating.Score, thresholds[category], nil
}
