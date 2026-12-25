package monitor

import (
	"cmp"
	"context"
	"database/sql"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/go-faster/errors"
	"github.com/sleroq/reactor/src/db"
)

type VoterDay struct {
	Day               string         `json:"day"`
	UserID            int64          `json:"userId"`
	PosReactions      int            `json:"posReactions"`
	CritiqueReactions int            `json:"critiqueReactions"`
	SympathyReactions int            `json:"sympathyReactions"`
	PaidStars         int            `json:"paidStars"`
	PosReplies        int            `json:"posReplies"`
	NegReplies        int            `json:"negReplies"`
	PosScore          int            `json:"posScore"`
	NegScore          int            `json:"negScore"`
	PositiveEmojis    map[string]int `json:"positiveEmojis"`
	CritiqueEmojis    map[string]int `json:"critiqueEmojis"`
}

var moscow = time.FixedZone("MSK", 3*3600)

type voterKey struct {
	day    string
	userID int64
}

type voterDays map[voterKey]*VoterDay

func (days voterDays) at(sent time.Time, userID int64) *VoterDay {
	key := voterKey{sent.In(moscow).Format(time.DateOnly), userID}
	if days[key] == nil {
		days[key] = &VoterDay{
			Day: key.day, UserID: userID,
			PositiveEmojis: make(map[string]int),
			CritiqueEmojis: make(map[string]int),
		}
	}
	return days[key]
}

func voterEmoji(r db.Reaction) string {
	if r.DocumentID != 0 {
		return "custom:" + strconv.FormatInt(r.DocumentID, 10)
	}
	return r.Emoticon
}

func (days voterDays) reaction(r db.Reaction, points int) {
	if points >= -1 && points <= 1 {
		return
	}
	day := days.at(r.SentDate, r.UserID)
	switch {
	case points <= critiqueMax:
		day.CritiqueReactions++
		day.CritiqueEmojis[voterEmoji(r)]++
		day.NegScore += points
	case points <= sympathyMax:
		day.SympathyReactions++
	default:
		day.PosReactions++
		if !isPaid(r) {
			day.PositiveEmojis[voterEmoji(r)]++
		}
		day.PaidStars += r.PaidStars
		day.PosScore += points
	}
}

// Unlike post ratings, voter sentiment includes every classified reply at its raw score.
func (days voterDays) reply(sent time.Time, userID int64, points int) {
	day := days.at(sent, userID)
	if points > 0 {
		day.PosReplies++
		day.PosScore += points
	} else {
		day.NegReplies++
		day.NegScore += points
	}
}

func VoterDays(ctx context.Context, tx *sql.Tx, chat int64) ([]*VoterDay, error) {
	var scores scoreContext
	var err error
	scores.emojiScores, err = db.LoadEmojiScoreEntries(tx)
	if err != nil {
		return nil, err
	}
	scores.customScores, err = db.LoadCustomEmojiScores(tx)
	if err != nil {
		return nil, err
	}
	days := make(voterDays)
	err = db.VisitVoterReactions(ctx, tx, chat, func(reactions []db.Reaction, contexts map[string]db.EmojiScoreEntry) {
		scores.contextScores = contexts
		scoreReactions(reactions, time.Time{}, scores, days.reaction)
	})
	if err != nil {
		return nil, errors.Errorf("reading voter reactions: %w", err)
	}
	if err := db.VisitVoterReplies(ctx, tx, chat, days.reply); err != nil {
		return nil, errors.Errorf("reading voter replies: %w", err)
	}
	return slices.SortedFunc(maps.Values(days), func(a, b *VoterDay) int {
		return cmp.Or(cmp.Compare(a.Day, b.Day), cmp.Compare(a.UserID, b.UserID))
	}), nil
}
