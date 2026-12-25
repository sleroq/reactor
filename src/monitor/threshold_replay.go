package monitor

import (
	"slices"
	"time"

	"github.com/sleroq/reactor/src/db"
)

// Replay the decision snapshot without reordering votes: the scorer uses the
// first eligible reaction per voter. Negative events can undo a crossing.
func thresholdReachedAt(msg db.Message, reactions []db.Reaction, replies []db.Message, scores scoreContext, threshold int) int64 {
	if msg.SentDate.Unix() <= 0 || len(reactions) == 0 {
		return 0
	}
	seconds := make([]int64, 0, len(reactions)+len(replies))
	for _, r := range reactions {
		// Paid reactions use a synthetic message-time timestamp.
		if isPaid(r) {
			return 0
		}
		seconds = append(seconds, r.SentDate.Unix())
	}
	for _, reply := range replies {
		seconds = append(seconds, reply.SentDate.Unix())
	}
	slices.Sort(seconds)
	if seconds[0] < msg.SentDate.Unix() {
		return 0
	}

	scores.observe, scores.trace = nil, nil
	for _, at := range slices.Compact(seconds) {
		cutoff := time.Unix(at+1, 0).Add(-time.Nanosecond)
		if rateMessageBreakdown(reactions, replies, msg, cutoff, scores).Score <= threshold {
			continue
		}
		// If replies alone suffice, even in a mixed second, we cannot
		// attribute this first crossing to a reaction.
		prior := slices.DeleteFunc(slices.Clone(reactions), func(r db.Reaction) bool { return r.SentDate.Unix() >= at })
		if rateMessageBreakdown(prior, replies, msg, cutoff, scores).Score > threshold {
			return 0
		}
		return at
	}
	return 0
}

func (r liveRating) crossingTime(msg db.Message, reactions []db.Reaction, threshold int, decision time.Time) int64 {
	if slices.ContainsFunc(reactions, func(v db.Reaction) bool { return v.SentDate.After(decision) }) ||
		slices.ContainsFunc(r.replies, func(reply db.Message) bool { return reply.SentDate.After(decision) }) {
		return 0
	}
	return thresholdReachedAt(msg, reactions, r.replies, r.scores, threshold)
}
