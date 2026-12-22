package bot

import (
	"context"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

func (b *Bot) GetHistory(ctx context.Context, chat db.Chat, page db.HistoryPage) ([]tg.MessageClass, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	result, err := b.api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
		Peer:  &tg.InputPeerChannel{ChannelID: chat.ID, AccessHash: chat.AccessHash},
		MinID: page.After, OffsetID: page.Before, Limit: 100,
	})
	if err != nil {
		return nil, errors.Errorf("fetch history: %w", err)
	}
	messages, ok := result.(tg.ModifiedMessagesMessages)
	if !ok {
		return nil, errors.Errorf("unexpected history response %T", result)
	}
	return messages.GetMessages(), nil
}
