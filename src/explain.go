package main

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/gotd/td/telegram/message/styling"
	"github.com/sleroq/reactor/src/monitor"
)

func formatRating(score, threshold int) styling.StyledTextOption {
	// Forwarding requires a score strictly above the threshold.
	return styling.Bold(fmt.Sprintf("%d / %d", score, threshold+1))
}

func formatExplanation(x monitor.RatingExplanation, username string) []styling.StyledTextOption {
	text := []styling.StyledTextOption{
		formatRating(x.Score, x.Threshold), styling.Plain(" - " + x.Category),
	}
	text = append(text, formatReactions(x.Reactions)...)
	text = append(text, formatReplies(x, username)...)
	if x.StopWordPenalty != 0 {
		text = append(text, section("Stop words", x.StopWordPenalty)...)
		text = append(text, styling.Plain(" "), styling.Italic(fmt.Sprintf("(×%d)", x.StopWordCount)))
	}
	return text
}

func formatDelta(n int) string {
	if n == 0 {
		return "0"
	}
	return fmt.Sprintf("%+d", n)
}

func section(title string, total int) []styling.StyledTextOption {
	return []styling.StyledTextOption{
		styling.Plain("\n\n"), styling.Bold(title), styling.Plain(" "), styling.Code(formatDelta(total)),
	}
}

func formatReactions(groups []monitor.ReactionExplanation) []styling.StyledTextOption {
	total := 0
	for _, g := range groups {
		total += g.Total
	}
	text := section("Reactions", total)
	const limit = 4
	shown := 0
	// Keep reasons visible ahead of routine reactions.
	for _, detailed := range []bool{true, false} {
		for _, g := range groups {
			if shown == limit {
				break
			}
			if detailed != (g.Reason != "") {
				continue
			}
			text = append(text, formatReaction(g)...)
			shown++
		}
	}
	if len(groups) > limit {
		text = append(text, styling.Plain("\n- "), styling.Italic(fmt.Sprintf("+%d more", len(groups)-limit)))
	}
	return text
}

func formatReaction(g monitor.ReactionExplanation) []styling.StyledTextOption {
	text := []styling.StyledTextOption{
		styling.Plain(fmt.Sprintf("\n- %s×%d ", cmp.Or(g.Emoji, "?"), g.Count)), styling.Code(formatDelta(g.Total)),
	}
	switch {
	case g.Reason != "":
		if reason := cleanReason(g.Reason); reason != "" {
			return append(text, styling.Plain(" — "), styling.Italic(reason))
		}
	case g.Custom && g.Source == "fallback":
		return append(text, styling.Plain(" "), styling.Italic("(custom fallback)"))
	case g.Custom:
		return append(text, styling.Plain(" "), styling.Italic("(custom)"))
	case g.Source == "fallback" || g.Source == "manual":
		return append(text, styling.Plain(" "), styling.Italic("("+g.Source+")"))
	}
	return text
}

func cleanReason(reason string) string {
	reason = strings.Join(strings.Fields(reason), " ")
	for _, prefix := range []string{"context:", "custom model:"} {
		reason = strings.TrimSpace(strings.TrimPrefix(reason, prefix))
	}
	runes := []rune(reason)
	return string(runes[:min(len(runes), 60)])
}

func formatReplies(x monitor.RatingExplanation, username string) []styling.StyledTextOption {
	total := 0
	for _, r := range x.Replies {
		total += r.Delta
	}
	text := section("Replies", total)
	var notes []string
	if x.NeutralReplies > 0 {
		notes = append(notes, fmt.Sprintf("%d neutral", x.NeutralReplies))
	}
	if x.SelfReplies > 0 {
		notes = append(notes, fmt.Sprintf("%d self", x.SelfReplies))
	}
	limit := 4
	if x.StopWordPenalty != 0 {
		limit--
	}
	if n := len(x.Replies); n > limit {
		notes = append(notes, fmt.Sprintf("showing %d/%d", limit, n))
	}
	if len(notes) > 0 {
		text = append(text, styling.Italic(" ("+strings.Join(notes, ", ")+")"))
	}
	chatPath := username
	if chatPath == "" && x.ChatID > 0 {
		chatPath = "c/" + strconv.FormatInt(x.ChatID, 10)
	}
	for _, r := range x.Replies[:min(len(x.Replies), limit)] {
		text = append(text, formatReply(r, chatPath)...)
	}
	return text
}

func formatReply(r monitor.ReplyExplanation, chatPath string) []styling.StyledTextOption {
	points := formatDelta(r.Points)
	if r.Delta != r.Points || r.Cap != 0 {
		points += " → " + formatDelta(r.Delta)
	}
	quote := "“" + r.Snippet + "”"
	var text []styling.StyledTextOption
	if chatPath != "" && r.MessageID > 0 {
		url := "https://t.me/" + chatPath + "/" + strconv.Itoa(r.MessageID)
		text = append(text, styling.Plain("\n- "), styling.TextURL(quote, url), styling.Plain(" "))
	} else {
		text = append(text, styling.Plain("\n- "+quote+" "))
	}
	text = append(text, styling.Code(points))
	var notes []string
	if r.Cap != 0 {
		notes = append(notes, "cap "+formatDelta(r.Cap))
	}
	if r.Source == "regex" || r.Source == "phrase" {
		notes = append(notes, r.Source)
	}
	if len(notes) > 0 {
		text = append(text, styling.Italic(" ("+strings.Join(notes, ", ")+")"))
	}
	if reason := cleanReason(r.Reason); reason != "" {
		text = append(text, styling.Plain(" — "), styling.Italic(reason))
	}
	return text
}
