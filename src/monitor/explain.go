package monitor

import (
	"cmp"
	"context"
	"github.com/sleroq/reactor/src/db"
	"github.com/sleroq/reactor/src/helpers"
	"slices"
	"strings"
)

type RatingExplanation struct {
	ChatID                         int64
	Score, Threshold               int
	Category                       string
	Reactions                      []ReactionExplanation
	Replies                        []ReplyExplanation
	NeutralReplies, SelfReplies    int
	StopWordCount, StopWordPenalty int
}

type ReactionExplanation struct {
	Emoji                string
	Custom               bool
	Count, Points, Total int
	Source, Reason       string
	PaidStars            int
	DocumentID           int64
}

type ReplyExplanation struct {
	UserID             int64
	MessageID          int
	Snippet, Source    string
	Points, Delta, Cap int
}

type ratingTrace struct {
	RatingExplanation
	models   map[int]string
	selected map[int64]ReplyExplanation
}

func (m Monitor) ExplainMessageRating(ctx context.Context, chatID int64, messageID int) (RatingExplanation, error) {
	trace := ratingTrace{
		models:   make(map[int]string),
		selected: make(map[int64]ReplyExplanation),
	}
	score, threshold, err := m.messageRating(ctx, chatID, messageID, &trace)
	if err != nil {
		return RatingExplanation{}, err
	}
	trace.ChatID = chatID
	trace.Score, trace.Threshold = score, threshold
	slices.SortFunc(trace.Replies, func(a, b ReplyExplanation) int { return cmp.Compare(a.MessageID, b.MessageID) })
	return trace.RatingExplanation, nil
}

func (t *ratingTrace) addReaction(r db.Reaction, entry db.EmojiScoreEntry) {
	emoji := helpers.NormalizeEmoji(r.Emoticon)
	stars := 0
	if isPaid(r) {
		emoji = helpers.PaidReactionEmoticon
		stars = max(1, r.PaidStars)
	}
	for i := range t.Reactions {
		group := &t.Reactions[i]
		if group.Emoji == emoji && group.DocumentID == r.DocumentID && group.Points == entry.Score {
			group.Count++
			group.PaidStars += stars
			group.Total += entry.Score
			return
		}
	}
	group := ReactionExplanation{
		Emoji: emoji, Custom: r.DocumentID != 0, DocumentID: r.DocumentID, Source: entry.Source, Reason: entry.Reason,
		Count: 1, Points: entry.Score, Total: entry.Score, PaidStars: stars,
	}
	t.Reactions = append(t.Reactions, group)
}

func (t *ratingTrace) ignore(reply, parent db.Message) {
	if parent.UserID != 0 && reply.UserID == parent.UserID {
		t.SelfReplies++
	} else {
		t.NeutralReplies++
	}
}

func (t *ratingTrace) selectReply(reply db.Message, points int, source string) {
	if source == "model" {
		source += ":" + t.models[reply.ID]
	}
	t.selected[reply.UserID] = ReplyExplanation{
		UserID: reply.UserID, MessageID: reply.ID,
		Snippet: replySnippet(reply.Body), Source: source, Points: points,
	}
}

func replySnippet(body string) string {
	const maxWords, maxRunes = 3, 20
	words := strings.Fields(body)
	snippet := []rune(strings.Join(words[:min(len(words), maxWords)], " "))
	if len(words) <= maxWords && len(snippet) <= maxRunes {
		return string(snippet)
	}
	return strings.TrimSpace(string(snippet[:min(len(snippet), maxRunes-1)])) + "…"
}

func (t *ratingTrace) addReply(userID int64, delta, previous int, reacted bool) {
	reply := t.selected[userID]
	reply.Delta = delta
	if reacted && absInt(previous+delta) == 10 {
		reply.Cap = previous + delta
	}
	t.Replies = append(t.Replies, reply)
}
