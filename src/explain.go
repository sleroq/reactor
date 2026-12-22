package main

import (
	"fmt"
	"strings"

	"github.com/sleroq/reactor/src/monitor"
)

func formatExplanation(x monitor.RatingExplanation) string {
	lines := []string{fmt.Sprintf("%d / %d · %s", x.Score, x.Threshold, x.Category), formatReactions(x.Reactions)}
	total := 0
	for _, reply := range x.Replies {
		total += reply.Delta
	}
	summary := fmt.Sprintf("Replies %+d", total)
	if x.NeutralReplies > 0 {
		summary += fmt.Sprintf(" · %d neutral", x.NeutralReplies)
	}
	if x.SelfReplies > 0 {
		summary += fmt.Sprintf(" · %d self", x.SelfReplies)
	}
	limit := 3
	if x.StopWordPenalty != 0 {
		limit--
	}
	if n := len(x.Replies); n > limit {
		summary += fmt.Sprintf(" · showing %d/%d", limit, n)
	}
	lines = append(lines, summary)
	for _, r := range x.Replies[:min(len(x.Replies), limit)] {
		lines = append(lines, formatReply(r))
	}
	if x.StopWordPenalty != 0 {
		lines = append(lines, fmt.Sprintf("Stop words ×%d: %+d", x.StopWordCount, x.StopWordPenalty))
	}
	return strings.Join(lines, "\n")
}

func formatReply(r monitor.ReplyExplanation) string {
	points := fmt.Sprintf("%+d", r.Points)
	if r.Delta != r.Points || r.Cap != 0 {
		points += fmt.Sprintf(" → %+d", r.Delta)
	}
	if r.Cap != 0 {
		points += fmt.Sprintf(" (cap %+d)", r.Cap)
	}
	source := strings.Join(strings.Fields(r.Source), " ")
	return fmt.Sprintf("“%s” %s · %.20s", r.Snippet, points, source)
}

func formatReactions(groups []monitor.ReactionExplanation) string {
	total := 0
	var parts []string
	const limit = 3
	for _, g := range groups {
		total += g.Total
	}
	// Keep Stars and model explanations visible ahead of routine reactions.
	for _, detailed := range []bool{true, false} {
		for _, g := range groups {
			if len(parts) == limit {
				break
			}
			if detailed != (g.PaidStars > 0 || g.Reason != "") {
				continue
			}
			parts = append(parts, formatReaction(g))
		}
	}
	if len(groups) > limit {
		parts = append(parts, fmt.Sprintf("%d more", len(groups)-limit))
	}
	return strings.Join(append([]string{fmt.Sprintf("Reactions %+d", total)}, parts...), " · ")
}

func formatReaction(g monitor.ReactionExplanation) string {
	emoji := g.Emoji
	if emoji == "" {
		emoji = "?"
	}
	source := g.Source
	if g.Custom && !strings.HasPrefix(source, "custom ") {
		source = "custom " + source
	}
	if g.Reason != "" {
		source += fmt.Sprintf(": %.60s", strings.Join(strings.Fields(g.Reason), " "))
	}
	count := g.Count
	if g.PaidStars > 0 {
		count = g.PaidStars
	}
	return fmt.Sprintf("%s×%d %+d %s", emoji, count, g.Total, source)
}
