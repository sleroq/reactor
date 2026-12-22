package bot

import (
	"context"
	"fmt"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/sleroq/reactor/src/db"
)

func (b *Bot) GetMessagesReactions(ctx context.Context, chat db.Chat, batch []db.Message) ([]*tg.UpdateMessageReactions, error) {
	messages := make([]int, 0, len(batch))
	for _, msg := range batch {
		messages = append(messages, msg.ID)
	}
	update, err := b.api.MessagesGetMessagesReactions(ctx, &tg.MessagesGetMessagesReactionsRequest{
		Peer: &tg.InputPeerChannel{ChannelID: chat.ID, AccessHash: chat.AccessHash},
		ID:   messages,
	})
	if err != nil {
		return nil, errors.Errorf("getting reactions update for message: %w", err)
	}

	updates, ok := update.(*tg.Updates)
	if !ok {
		return nil, fmt.Errorf("unexpected update type: %T", update)
	}

	reactionUpdates := make([]*tg.UpdateMessageReactions, 0, len(updates.Updates))
	for _, update := range updates.Updates {
		reactionUpdate, ok := update.(*tg.UpdateMessageReactions)
		if !ok {
			return nil, fmt.Errorf("unexpected update type: %T", update)
		}
		reactionUpdates = append(reactionUpdates, reactionUpdate)
	}
	return reactionUpdates, nil
}

func (b *Bot) GetReactionsList(ctx context.Context, msg db.Message, accessHash int64) (*tg.MessagesMessageReactionsList, error) {
	request := &tg.MessagesGetMessageReactionsListRequest{
		Peer: &tg.InputPeerChannel{ChannelID: msg.ChatID, AccessHash: accessHash},
		ID:   msg.ID, Limit: 100,
	}
	var result tg.MessagesMessageReactionsList
	seen := make(map[string]bool)
	for {
		page, err := b.api.MessagesGetMessageReactionsList(ctx, request)
		if err != nil {
			return nil, singleMessageError(msg.ID, err)
		}
		if request.Offset == "" {
			result.Count = page.Count
		}
		if page.Count != result.Count {
			return nil, fmt.Errorf("reaction count changed for message %d during pagination", msg.ID)
		}
		result.Reactions = append(result.Reactions, page.Reactions...)
		result.Users = append(result.Users, page.Users...)
		result.Chats = append(result.Chats, page.Chats...)
		if page.NextOffset == "" {
			if len(result.Reactions) != result.Count {
				return nil, fmt.Errorf("message %d: got %d of %d reactions", msg.ID, len(result.Reactions), result.Count)
			}
			return &result, nil
		}
		if seen[page.NextOffset] || len(page.Reactions) == 0 || len(result.Reactions) > result.Count {
			return nil, fmt.Errorf("invalid reaction pagination for message %d", msg.ID)
		}
		seen[page.NextOffset] = true
		request.SetOffset(page.NextOffset)
	}
}

func singleMessageError(id int, err error) error {
	if tgerr.IsCode(err, 400) && (tg.IsMsgIDInvalid(err) || tg.IsMessageIDInvalid(err)) {
		return fmt.Errorf("message %d: %w: %w", id, db.ErrMessageGone, err)
	}
	return errors.Errorf("fetching message %d: %w", id, err)
}
