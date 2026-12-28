package bot

import (
	"context"
	"fmt"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

func (b *Bot) GetMessageText(ctx context.Context, chat tg.InputChannel, msgID int) (string, error) {
	messages, err := b.api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: &tg.InputChannel{ChannelID: chat.ChannelID, AccessHash: chat.AccessHash},
		ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: msgID}},
	})
	if err != nil {
		return "", singleMessageError(msgID, err)
	}

	result, ok := messages.(tg.ModifiedMessagesMessages)
	if !ok {
		return "", fmt.Errorf("unexpected messages type: %T", messages)
	}
	items := result.GetMessages()
	if len(items) == 0 {
		return "", errors.Errorf("message %d missing: %w", msgID, db.ErrMessageGone)
	}
	switch msg := items[0].(type) {
	case *tg.MessageEmpty:
		return "", errors.Errorf("message %d empty: %w", msgID, db.ErrMessageGone)
	case *tg.Message:
		return msg.Message, nil
	default:
		return "", fmt.Errorf("unexpected message type: %T", msg)
	}
}

// ForwardOrigin reads the channel entity attached to the forwarded message,
// even when Telegram only includes a minimal peer that isn't in the cache.
func (b *Bot) ForwardOrigin(ctx context.Context, group *tg.Channel, messageID int, originID int64) (*tg.Channel, error) {
	result, err := b.channelMessage(ctx, group, messageID)
	if err != nil {
		return nil, err
	}
	return tg.EntitiesFrom(nil, result.GetChats()).Channels[originID], nil
}

func (b *Bot) MessageSender(ctx context.Context, group *tg.Channel, messageID int, userID int64) (*tg.User, error) {
	result, err := b.channelMessage(ctx, group, messageID)
	if err != nil {
		return nil, err
	}
	return tg.EntitiesFrom(result.GetUsers(), nil).Users[userID], nil
}

func (b *Bot) channelMessage(ctx context.Context, group *tg.Channel, messageID int) (tg.ModifiedMessagesMessages, error) {
	messages, err := b.api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: &tg.InputChannel{ChannelID: group.ID, AccessHash: group.AccessHash},
		ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: messageID}},
	})
	if err != nil {
		return nil, err
	}
	result, ok := messages.(tg.ModifiedMessagesMessages)
	if !ok {
		return nil, fmt.Errorf("unexpected messages type: %T", messages)
	}
	return result, nil
}

func (b *Bot) GetMessages(ctx context.Context, chatID, accessHash int64, messageIDs []int) ([]tg.MessageClass, error) {
	ids := make([]tg.InputMessageClass, 0, len(messageIDs))
	for _, messageID := range messageIDs {
		ids = append(ids, &tg.InputMessageID{ID: messageID})
	}

	messages, err := b.api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: &tg.InputChannel{ChannelID: chatID, AccessHash: accessHash},
		ID:      ids,
	})
	if err != nil {
		return nil, errors.Errorf("getting channel messages from telegram: %w", err)
	}

	switch messages := messages.(type) {
	case *tg.MessagesMessages:
		return messages.Messages, nil
	case *tg.MessagesChannelMessages:
		return messages.Messages, nil
	default:
		return nil, fmt.Errorf("unexpected messages type: %T", messages)
	}
}
