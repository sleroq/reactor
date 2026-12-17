package monitor

import (
	"database/sql"
	"fmt"
	"go.uber.org/zap"
	"slices"
	"sync"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"regexp"
	"strings"
	"time"

	"github.com/sleroq/reactor/src/db"
	"github.com/sleroq/reactor/src/helpers"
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
	ForwardMessages(db.Chat, tg.InputPeerClass, []db.Message, []int64, bool) error
	GetHistory(db.Chat, db.HistoryPage) ([]tg.MessageClass, error)
	GetCustomEmoji([]int64) (map[int64]string, error)
	GetMessages(int64, int64, []int) ([]tg.MessageClass, error)
	GetMessageText(tg.InputChannel, int) (string, error)
	GetMessagesReactions(db.Chat, []db.Message) ([]*tg.UpdateMessageReactions, error)
	GetReactionsList(db.Message, int64) (*tg.MessagesMessageReactionsList, error)
}

type Options struct {
	Thresholds             Thresholds
	ThresholdHistoryWindow time.Duration
	ThresholdMaturityAge   time.Duration
	TargetForwardsPerDay   int
	Chats                  Chats
	NoQuoteWhitelist       []int64
	NarrowRange            time.Duration
	WideRange              time.Duration
	NarrowFrequency        time.Duration
	WideFrequency          time.Duration
	Recover                bool
}

type Monitor struct {
	db              *sql.DB
	bot             telegramClient
	options         Options
	thresholdsMu    *sync.Mutex
	thresholdsCache map[int64]cachedThresholds
	logger          *zap.SugaredLogger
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
		db,
		bot,
		options,
		&sync.Mutex{},
		make(map[int64]cachedThresholds),
		logger,
	}
}

func (m Monitor) UpdateMessage(chat tg.InputChannel, msg db.Message) (db.Message, error) {
	newText, err := m.bot.GetMessageText(chat, msg.ID)
	if err != nil {
		return db.Message{}, errors.Wrap(err, "getting new message text")
	}

	if msg.Body != newText {
		fmt.Println("message text is different, updating message")
		msg.Body = newText
		err = db.UpdateMessageBody(m.db, msg)
		if err != nil {
			return db.Message{}, errors.Wrap(err, "updating message body with new one")
		}
	}

	return msg, nil
}

func (m Monitor) syncReactions(new tg.MessageReactions, msg db.Message, accessHash int64) (reactions []db.Reaction, err error) {
	old, err := db.GetSavedReactions(m.db, msg.ChatID, msg.ID)
	if err != nil {
		return nil, errors.Wrap(err, "getting saved reactions")
	}

	totalReactions := 0
	for _, result := range new.Results {
		totalReactions += result.Count
	}

	peers := new.RecentReactions
	if len(peers) != totalReactions {
		list, err := m.bot.GetReactionsList(msg, accessHash)
		if err != nil {
			return nil, errors.Wrap(err, "getting reactions list")
		}
		peers = list.Reactions
	}
	reactions, err = m.asReactions(peers, msg)
	if err != nil {
		return nil, err
	}
	if err := db.SyncPeerReactions(m.db, old, reactions); err != nil {
		return nil, errors.Wrap(err, "syncing reactions")
	}

	return reactions, nil
}

func (m Monitor) asReactions(tgReactions []tg.MessagePeerReaction, msg db.Message) ([]db.Reaction, error) {
	documentIDs := make([]int64, 0)
	for _, reaction := range tgReactions {
		if custom, ok := reaction.Reaction.(*tg.ReactionCustomEmoji); ok {
			documentIDs = append(documentIDs, custom.DocumentID)
		}
	}

	customEmoji, err := m.bot.GetCustomEmoji(documentIDs)
	if err != nil {
		return nil, errors.Wrap(err, "getting custom emoji")
	}

	reactions, err := helpers.AsReactions(tgReactions, customEmoji, msg.ChatID, msg.ID)
	if err != nil {
		return nil, errors.Wrap(err, "converting reaction")
	}
	return reactions, nil
}

func (m Monitor) rateMessage(reactions []db.Reaction, msg db.Message) (int, error) {
	return m.rateMessageAt(reactions, msg, time.Time{})
}

func (m Monitor) rateMessageAt(reactions []db.Reaction, msg db.Message, cutoff time.Time) (int, error) {
	replies, err := db.GetReplies(m.db, msg.ChatID, msg.ID)
	if err != nil {
		return 0, errors.Wrap(err, "getting replies from database")
	}
	return rateMessageWithReplies(reactions, replies, msg, cutoff)
}

func rateMessageWithReplies(reactions []db.Reaction, replies []db.Message, msg db.Message, cutoff time.Time) (int, error) {
	usersReactions := make(map[int64]int)
	for _, reaction := range reactions {
		if !cutoff.IsZero() && reaction.SentDate.After(cutoff) {
			continue
		}
		if _, ok := usersReactions[reaction.UserID]; !ok {
			emotePositivity := 8
			if reaction.DocumentID == 0 {
				var err error
				emotePositivity, err = helpers.ReactionPositivity(reaction.Emoticon)
				if err != nil {
					fmt.Println("error getting reaction positivity:", err, "for message id:", msg.ID)
					emotePositivity = 1
				}
			} else if positivity, err := helpers.ReactionPositivity(reaction.Emoticon); err == nil && positivity < 0 {
				emotePositivity = positivity
			}
			usersReactions[reaction.UserID] = emotePositivity
		}
	}

	if !cutoff.IsZero() {
		replies = slices.DeleteFunc(replies, func(reply db.Message) bool {
			return reply.SentDate.After(cutoff)
		})
	}

	positiveRepliedUsers, err := helpers.PositiveReplies(replies)
	if err != nil {
		return 0, errors.Wrap(err, "getting positive replied users")
	}

	for userID := range positiveRepliedUsers {
		if _, ok := usersReactions[userID]; !ok {
			// Replied to msg - 8
			usersReactions[userID] = 8
		} else {
			// Replied and reacted to msg - 10
			usersReactions[userID] = 10
		}
	}

	totalRating := 0
	for _, reaction := range usersReactions {
		totalRating += reaction
	}

	stopWordCount := countStopWords(msg.Body)
	for _, reply := range replies {
		if reply.UserID == msg.UserID {
			stopWordCount += countStopWords(reply.Body)
		}
	}
	totalRating += stopWordCount * -10

	return totalRating, nil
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

	messages, err := db.GetMessagesBetween(
		m.db,
		chatID,
		now.Add(-m.options.ThresholdHistoryWindow-m.options.ThresholdMaturityAge),
		now.Add(-m.options.ThresholdMaturityAge),
	)
	if err != nil {
		return nil, errors.Wrap(err, "getting mature messages")
	}
	reactions, err := db.GetReactionsForMessagesBetween(
		m.db,
		chatID,
		now.Add(-m.options.ThresholdHistoryWindow-m.options.ThresholdMaturityAge),
		now.Add(-m.options.ThresholdMaturityAge),
	)
	if err != nil {
		return nil, errors.Wrap(err, "getting reactions for mature messages")
	}
	replies, err := db.GetRepliesForMessagesBetween(
		m.db,
		chatID,
		now.Add(-m.options.ThresholdHistoryWindow-m.options.ThresholdMaturityAge),
		now.Add(-m.options.ThresholdMaturityAge),
	)
	if err != nil {
		return nil, errors.Wrap(err, "getting replies for mature messages")
	}

	reactionsByMessage := make(map[int][]db.Reaction)
	for _, reaction := range reactions {
		reactionsByMessage[reaction.MessageID] = append(reactionsByMessage[reaction.MessageID], reaction)
	}
	repliesByMessage := make(map[int][]db.Message)
	for _, reply := range replies {
		repliesByMessage[reply.ReplyTo] = append(repliesByMessage[reply.ReplyTo], reply)
	}

	ratings := map[messageCategory][]int{
		textCategory:    {},
		photoCategory:   {},
		forwardCategory: {},
	}
	for _, msg := range messages {
		rating, err := rateMessageWithReplies(
			reactionsByMessage[msg.ID],
			repliesByMessage[msg.ID],
			msg,
			msg.SentDate.Add(m.options.ThresholdMaturityAge),
		)
		if err != nil {
			return nil, errors.Wrap(err, "rating threshold sample")
		}
		category := categoryOf(msg)
		ratings[category] = append(ratings[category], rating)
	}

	thresholds := make(map[messageCategory]int, 3)
	targetCount := m.options.TargetForwardsPerDay * int(m.options.ThresholdHistoryWindow/(24*time.Hour))
	thresholds[textCategory] = percentileThreshold(ratings[textCategory], len(messages), targetCount, m.options.Thresholds.Text, m.options.Thresholds.TextMax)
	thresholds[photoCategory] = percentileThreshold(ratings[photoCategory], len(messages), targetCount, m.options.Thresholds.Photo, m.options.Thresholds.PhotoMax)
	thresholds[forwardCategory] = percentileThreshold(ratings[forwardCategory], len(messages), targetCount, m.options.Thresholds.Forward, m.options.Thresholds.ForwardMax)

	thresholds[textCategory] = max(thresholds[textCategory], textThresholdMinimum(thresholds[photoCategory], m.options.Thresholds.TextIncreasePercent), textThresholdMinimum(thresholds[forwardCategory], m.options.Thresholds.TextIncreasePercent))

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

// textThresholdMinimum rounds up so the text threshold is at least increasePercent higher.
func textThresholdMinimum(threshold, increasePercent int) int {
	return (threshold*(100+increasePercent) + 99) / 100
}

func (m Monitor) MessageRating(chatID int64, messageID int) (rating, threshold int, err error) {
	m.logger.Infof("calculating rating for message %d", messageID)

	msg, err := db.GetMessage(m.db, chatID, messageID)
	if err != nil {
		return 0, 0, err
	}
	chats, err := db.GetOnlySavedChats([]tg.InputPeerChannel{{ChannelID: chatID}}, m.db)
	if err != nil {
		return 0, 0, errors.Wrap(err, "getting saved chat")
	}
	if len(chats) == 0 {
		return 0, 0, sql.ErrNoRows
	}
	chat := chats[0]

	msg, err = m.UpdateMessage(tg.InputChannel{
		ChannelID:  chat.ID,
		AccessHash: chat.AccessHash,
	}, msg)
	if err != nil {
		return 0, 0, errors.Wrap(err, "updating message")
	}

	reactionsList, err := m.bot.GetReactionsList(msg, chat.AccessHash)
	if err != nil {
		return 0, 0, errors.Wrap(err, "getting reactions list for a message")
	}
	reactions, err := m.asReactions(reactionsList.Reactions, msg)
	if err != nil {
		return 0, 0, errors.Wrap(err, "converting reaction")
	}

	totalRating, err := m.rateMessage(reactions, msg)
	if err != nil {
		return 0, 0, errors.Wrap(err, "rating message")
	}

	thresholds, err := m.dynamicThresholds(chatID, time.Now())
	if err != nil {
		return 0, 0, errors.Wrap(err, "calculating dynamic threshold")
	}

	return totalRating, thresholds[categoryOf(msg)], nil
}
