package monitor

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"github.com/sleroq/reactor/src/db"
)

// Only the reactions selected by the scorer participate (one per voter).
type liveRating struct {
	RatingBreakdown
	scores  scoreContext
	votes   []vote
	replies []db.Message
}

type vote struct {
	userID int64
	at     time.Time
	points int
}

func (r *liveRating) observe(reaction db.Reaction, points int) {
	r.votes = append(r.votes, vote{reaction.UserID, reaction.SentDate, points})
}

func (r liveRating) support(msg db.Message, threshold int, previous, current []db.Reaction) db.Support {
	if msg.Forwarded {
		return db.Support{}
	}
	slices.SortFunc(r.votes, func(a, b vote) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.userID, b.userID)) })
	s := db.Support{ScoutIDs: earlyVoters(r.votes, msg.UserID)}
	// A prior score for an album can belong to a different sibling.
	if msg.GroupedID != 0 || r.Score <= threshold {
		return s
	}
	last, ok := r.decisiveVote(msg.UserID, threshold)
	if ok && onlyNewVote(previous, current, last.userID) {
		s.CloserID, s.VotedAt, s.Points = last.userID, last.at.Unix(), last.points
	}
	return s
}

func (r liveRating) decisiveVote(author int64, threshold int) (vote, bool) {
	n := len(r.votes)
	if n == 0 || r.votes[0].at.Unix() <= 0 {
		return vote{}, false
	}
	last := r.votes[n-1]
	if !last.supports(author) || r.Score-last.points > threshold || (n > 1 && r.votes[n-2].at.Equal(last.at)) {
		return vote{}, false
	}
	// Replies can cap a user's contribution, so don't subtract a combined vote.
	for _, reply := range r.replies {
		if reply.UserID == last.userID || !reply.SentDate.Before(last.at) {
			return vote{}, false
		}
	}
	return last, true
}

func (v vote) supports(author int64) bool {
	return v.at.Unix() > 0 && v.userID > 0 && v.userID != author && v.points > 1
}

// A tie spanning third place cannot be broken by Telegram's second precision.
func earlyVoters(votes []vote, author int64) []int64 {
	ids := make([]int64, 0, 3)
	var at time.Time
	start := 0
	for _, v := range votes {
		if !v.supports(author) {
			continue
		}
		if !v.at.Equal(at) {
			at = v.at
			start = len(ids)
		}
		if len(ids) == 3 {
			return ids[:start]
		}
		ids = append(ids, v.userID)
	}
	return ids
}

// Two simultaneous changes can cancel out in the total. Compare the actual
// inputs, including which emoji was selected first for each voter.
func onlyNewVote(previous, current []db.Reaction, id int64) bool {
	type key struct {
		emoji        string
		document, at int64
	}
	first := func(rows []db.Reaction) map[int64]key {
		result := make(map[int64]key, len(rows))
		for _, r := range rows {
			if _, seen := result[r.UserID]; !seen {
				result[r.UserID] = key{r.Emoticon, r.DocumentID, r.SentDate.Unix()}
			}
		}
		return result
	}
	before, after := first(previous), first(current)
	delete(after, id)
	return maps.Equal(before, after)
}
