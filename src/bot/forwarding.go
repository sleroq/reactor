package bot

import (
	"context"
	"slices"

	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

func (b *Bot) ForwardMessages(ctx context.Context, source db.Chat, destination tg.InputPeerClass, messages []db.Message, randomIDs []int64, noQuote bool) ([]int, error) {
	msgIDs := make([]int, 0, len(messages))
	for _, msg := range messages {
		msgIDs = append(msgIDs, msg.ID)
	}

	result, err := b.api.MessagesForwardMessages(ctx, &tg.MessagesForwardMessagesRequest{
		DropAuthor: noQuote,
		FromPeer: &tg.InputPeerChannel{
			ChannelID:  source.ID,
			AccessHash: source.AccessHash,
		},
		ID:       msgIDs,
		RandomID: randomIDs,
		ToPeer:   destination,
	})
	if err != nil {
		return nil, err
	}
	return forwardedIDs(result, destination, randomIDs), nil
}

func forwardedIDs(result tg.UpdatesClass, destination tg.InputPeerClass, randomIDs []int64) []int {
	var updates []tg.UpdateClass
	switch u := result.(type) {
	case interface{ GetUpdates() []tg.UpdateClass }:
		updates = u.GetUpdates()
	case *tg.UpdateShort:
		updates = []tg.UpdateClass{u.Update}
	}
	dest, _ := destination.(*tg.InputPeerChannel)
	var ids, channelIDs []int
	for _, update := range updates {
		switch u := update.(type) {
		case *tg.UpdateMessageID:
			if u.ID > 0 && slices.Contains(randomIDs, u.RandomID) {
				ids = append(ids, u.ID)
			}
		case *tg.UpdateNewChannelMessage:
			if id := forwardedChannelID(u.Message, dest); id > 0 {
				channelIDs = append(channelIDs, id)
			}
		}
	}
	// An explicit random ID mapping takes precedence over unrelated channel updates.
	if len(ids) < len(randomIDs) {
		ids = append(ids, channelIDs...)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func forwardedChannelID(message tg.MessageClass, dest *tg.InputPeerChannel) int {
	msg, ok := message.(*tg.Message)
	if !ok || dest == nil {
		return 0
	}
	peer, ok := msg.PeerID.(*tg.PeerChannel)
	if !ok || peer.ChannelID != dest.ChannelID {
		return 0
	}
	return msg.ID
}
