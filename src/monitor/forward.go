package monitor

import (
	"context"
	"fmt"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

// Identify peers independently of configuration order and access hash rotation.
func destinationKey(peer tg.InputPeerClass) string {
	switch p := peer.(type) {
	case *tg.InputPeerChannel:
		return fmt.Sprintf("channel:%d", p.ChannelID)
	case *tg.InputPeerChat:
		return fmt.Sprintf("chat:%d", p.ChatID)
	case *tg.InputPeerUser:
		return fmt.Sprintf("user:%d", p.UserID)
	case *tg.InputPeerSelf:
		return "self"
	default:
		return ""
	}
}

func (m Monitor) forward(ctx context.Context, chat db.Chat, msg db.Message, score, threshold int) error {
	noQuote := true
	for _, id := range m.options.NoQuoteWhitelist {
		if id == msg.FwdFromChannel || id == msg.FwdFromUser || id == msg.UserID {
			noQuote = false
			break
		}
	}
	var keys []string
	for _, peer := range m.options.Chats.Destinations {
		key := destinationKey(peer)
		if key == "" {
			return errors.Errorf("unsupported destination %T", peer)
		}
		keys = append(keys, key)
	}
	deliveries, err := db.QueueDeliveries(m.db, msg, keys, noQuote, categoryOf(msg).String(), score, threshold)
	if err != nil {
		return errors.Errorf("queueing deliveries: %w", err)
	}
	return m.deliver(ctx, chat, deliveries)
}

func (m Monitor) resumeDeliveries(ctx context.Context, chat db.Chat) error {
	deliveries, err := db.PendingDeliveries(m.db, chat.ID)
	if err != nil {
		return errors.Errorf("loading pending deliveries: %w", err)
	}
	return m.deliver(ctx, chat, deliveries)
}

func (m Monitor) deliver(ctx context.Context, chat db.Chat, deliveries []db.Delivery) error {
	peers := make(map[string]tg.InputPeerClass)
	for _, peer := range m.options.Chats.Destinations {
		peers[destinationKey(peer)] = peer
	}
	var failures []error
	for _, d := range deliveries {
		peer := peers[d.Destination]
		if peer == nil {
			failures = append(failures, errors.Errorf("pending destination %s is no longer configured", d.Destination))
			continue
		}
		if err := m.sendDelivery(ctx, chat, peer, d); err != nil {
			failures = append(failures, errors.Errorf("forwarding %d/%d to %s: %w", chat.ID, d.Messages[0].ID, d.Destination, err))
		}
	}
	return errors.Join(failures...)
}

func (m Monitor) sendDelivery(ctx context.Context, chat db.Chat, peer tg.InputPeerClass, d db.Delivery) error {
	if d.Category == "" {
		// Deliveries queued before stats tracking only have the source message.
		msg, err := db.GetMessage(m.db, chat.ID, d.Messages[0].ID)
		if err != nil {
			return errors.Errorf("loading pending message: %w", err)
		}
		d.Category = categoryOf(msg).String()
	}
	ids, err := m.bot.ForwardMessages(ctx, chat, peer, d.Messages, d.RandomIDs, d.NoQuote)
	if err != nil {
		return err
	}
	var channelID int64
	if channel, ok := peer.(*tg.InputPeerChannel); ok {
		channelID = channel.ChannelID
	}
	return db.CompleteDelivery(m.db, d, channelID, ids)
}
