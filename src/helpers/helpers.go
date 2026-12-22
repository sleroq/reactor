package helpers

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

const PaidReactionEmoticon = "⭐"

func PaidReactionPoints(stars int) int {
	if stars <= 1 {
		return 12
	}
	return 10 + min(8, 2+int(math.Round(2*math.Log2(float64(stars)))))
}

func IsContextDependentEmoji(emoticon string) bool {
	switch NormalizeEmoji(emoticon) {
	case "😭", "😢", "💔", "💀", "😨", "😱", "🤯", "🌚", "🗿":
		return true
	}
	return false
}

var ratingTable = map[string]int{
	"❤":     9,
	"👍":     8,
	"🤯":     4,
	"🥰":     9,
	"😢":     -5,
	"🍓":     6,
	"🔥":     9,
	"❤‍🔥":   10,
	"😭":     2,
	"🤔":     2,
	"🆒":     7,
	"😎":     7,
	"💯":     9,
	"🤝":     8,
	"😨":     -3,
	"😱":     -3,
	"😡":     -9,
	"🤬":     -10,
	"😁":     8,
	"👏":     8,
	"👻":     5,
	"👎":     -8,
	"🎉":     9,
	"🤩":     9,
	"🤮":     -10,
	"💩":     -9,
	"🙏":     5,
	"👌":     7,
	"🕊":     6,
	"🤡":     -7,
	"🥱":     -6,
	"🥴":     -2,
	"🐳":     5,
	"🌚":     -1,
	"🌭":     4,
	"😆":     9,
	"🤣":     9,
	"⚡️":    6,
	"🍌":     5,
	"🏆":     9,
	"💔":     -6,
	"🖕":     -10,
	"🤨":     -1,
	"😐":     -3,
	"🍾":     8,
	"💋":     9,
	"😈":     2,
	"😴":     -3,
	"🤓":     3,
	"👨‍💻":   6,
	"👀":     1,
	"🎃":     -2,
	"💘":     9,
	"🙈":     -2,
	"😇":     7,
	"✍️":    2,
	"🤗":     9,
	"🫡":     -3,
	"🎅":     4,
	"🎄":     4,
	"☃️":    5,
	"☃":     5,
	"💅":     4,
	"🤪":     -4,
	"🗿":     -1,
	"🙉":     -2,
	"😘":     9,
	"😍":     9,
	"🦄":     4,
	"💊":     -4,
	"🙊":     -2,
	"👾":     8,
	"🤷‍♂️":  1,
	"🤷‍":    1,
	"️🤷‍♀️": 1,
}

var positiveReplyPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^сука+$`),
	regexp.MustCompile(`(?i)^я[.!]*$`),
	regexp.MustCompile(`(?i)^\++$`),
	regexp.MustCompile(`(?i)^(плюс)+$`),
}

// NormalizeEmoji strips Unicode variation selector U+FE0F so equivalent forms
// like "⚡" and "⚡️" or "❤" and "❤️" share one lookup key.
func NormalizeEmoji(emoticon string) string {
	return strings.ReplaceAll(strings.TrimSpace(emoticon), "\ufe0f", "")
}

var normalizedRatingTable = func() map[string]int {
	out := make(map[string]int, len(ratingTable))
	for k, v := range ratingTable {
		out[NormalizeEmoji(k)] = v
	}
	return out
}()

// ReactionPositivity returns rating on scale from -10 to 10
// for any of Telegram reaction emojis.
func ReactionPositivity(emoticon string) (int, error) {
	if rating, ok := normalizedRatingTable[NormalizeEmoji(emoticon)]; ok {
		return rating, nil
	}

	return 0, errors.Errorf("Unknown emoticon: %s", emoticon)
}

var GOOD_WORDS = []string{
	"лол",
	"мы",
	"кек",
	"хех",
	"жиза",
	"жиз",
	"умер",
	"база",
	"секс",
	"нифега",
	"ржу",
	"ахах",
	"ахаха",
	"ахахах",
	"лмао",
	"хаха",
	"ого",
	"вау",
	"найс",
	"круто",
	"офигеть",
	"омг",
	"ппц",
	"жжешь",
	"браво",
	"респект",
	"класс",
	"супер",
	"молодец",
	"лучшая",
	"разрывная",
	"лучший",
	"угар",
	"гыгы",
	"красава",
	"мега",
	"ура",
	"збс",
	"агонь",
	"кайф",
	"топ",
	"лайк",
	"смех",
	"гениально",
	"ололо",
	"круть",
	"восторг",
	"шикарно",
	"бомба",
	"фантастика",
	"гуд",
	"кекусик",
	"ор",
	"ору",
	"орр",
	"недооц",
	"инсейн",
	"уфф",
}

var GOOD_PARTS = []string{
	"хах",
	"апх",
	"🥰",
	"👍",
	"❤",
	"согл",
	"база",
}

var (
	goodParts = compileReplyPatterns(GOOD_PARTS, false)
	goodWords = compileReplyPatterns(GOOD_WORDS, true)
)

type replyPatterns struct{ include, exclude *regexp.Regexp }

func (p replyPatterns) matches(body string) bool {
	return p.include.MatchString(body) && !p.exclude.MatchString(body)
}

func compileReplyPatterns(items []string, words bool) replyPatterns {
	var pattern strings.Builder
	var excludePattern strings.Builder
	pattern.WriteString(`(?i)(`)
	excludePattern.WriteString(`(?i)(`)

	for i, word := range items {
		if words {
			fmt.Fprintf(&pattern, `((^|[^\p{L}\p{N}_])%s($|[^\p{L}\p{N}_]))`, word)
			fmt.Fprintf(&excludePattern, `((^|[^\p{L}\p{N}_])(not\s|not|no\s|no|не\s|не)%s($|[^\p{L}\p{N}_]))`, word)
		} else {
			fmt.Fprintf(&pattern, `(%s)`, word)
			fmt.Fprintf(&excludePattern, `((not\s|not|no\s|no|не\s|не)[\p{L}\p{N}_]+%s)`, word)
		}

		if i+1 != len(items) {
			pattern.WriteString("|")
			excludePattern.WriteString("|")
		} else {
			pattern.WriteString(")")
			excludePattern.WriteString(")")
		}
	}

	return replyPatterns{regexp.MustCompile(pattern.String()), regexp.MustCompile(excludePattern.String())}
}

func IsPositiveReply(body string) bool {
	body = strings.TrimSpace(body)
	if body == "" || strings.HasPrefix(body, "/") {
		return false
	}
	runes := len([]rune(body))
	if runes < 12 && goodParts.matches(body) || runes < 22 && goodWords.matches(body) {
		return true
	}
	for _, p := range positiveReplyPatterns {
		if p.MatchString(body) {
			return true
		}
	}
	return false
}

// NormalizeShortPhrase canonicalizes short replies for fallback aggregation:
// lowercased, punctuation removed (keeping '+' and word chars), repeated
// characters collapsed to at most two, whitespace collapsed.
// Returns "" if the input is empty or longer than 20 runes.
func NormalizeShortPhrase(body string) string {
	body = strings.TrimSpace(body)
	if strings.HasPrefix(body, "/") || utf8.RuneCountInString(body) > 20 {
		return ""
	}
	var out []rune
	for _, r := range strings.ToLower(body) {
		if r != '+' && !unicode.In(r, unicode.Letter, unicode.Digit) && !unicode.IsSpace(r) {
			continue
		}
		n := len(out)
		if n >= 2 && out[n-1] == r && out[n-2] == r {
			continue
		}
		out = append(out, r)
	}
	return strings.Join(strings.Fields(string(out)), " ")
}

func AsReactions(tgReactions []tg.MessagePeerReaction, customEmoji map[int64]string, chatID int64, messageID int) ([]db.Reaction, error) {
	var reactions []db.Reaction
	for _, tgReaction := range tgReactions {
		sentDate := time.Unix(int64(tgReaction.Date), 0)
		userID, err := db.SignedPeerID(tgReaction.PeerID)
		if err != nil {
			return nil, errors.Errorf("identifying reacting peer: %w", err)
		}

		var emoticon string
		var documentId int64
		var paidStars int

		switch r := tgReaction.Reaction.(type) {
		case *tg.ReactionPaid:
			emoticon = PaidReactionEmoticon
			paidStars = 1
		case *tg.ReactionEmoji:
			emoticon = r.GetEmoticon()
		case *tg.ReactionCustomEmoji:
			documentId = r.GetDocumentID()
			emoticon = customEmoji[documentId]
		default:
			return nil, fmt.Errorf("unexpected reaction type: %s", tgReaction.String())
		}

		reaction := db.Reaction{
			ChatID:     chatID,
			MessageID:  messageID,
			UserID:     userID,
			Emoticon:   emoticon,
			DocumentID: documentId,
			PaidStars:  paidStars,
			SentDate:   sentDate,
			Flags:      tgReaction.Flags,
			Big:        tgReaction.Big,
		}

		reactions = append(reactions, reaction)
	}

	return reactions, nil
}
