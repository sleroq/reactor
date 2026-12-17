package helpers

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestAsReactionsSignedPeers(t *testing.T) {
	emoji := &tg.ReactionEmoji{Emoticon: "👍"}
	reactions, err := AsReactions([]tg.MessagePeerReaction{
		{PeerID: &tg.PeerUser{UserID: 7}, Reaction: emoji},
		{PeerID: &tg.PeerChannel{ChannelID: 7}, Reaction: emoji},
		{PeerID: &tg.PeerChat{ChatID: 42}, Reaction: emoji},
	}, nil, 10, 1)
	if err != nil || len(reactions) != 3 {
		t.Fatalf("reactions: %+v, %v", reactions, err)
	}
	for i, want := range []int64{7, -7, -42} {
		if reactions[i].UserID != want {
			t.Errorf("reaction %d: got ID %d, want %d", i, reactions[i].UserID, want)
		}
	}
}
