package monitor

import (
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

func (m Monitor) forward(chat db.Chat, msg db.Message) error {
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
	deliveries, err := db.QueueDeliveries(m.db, msg, keys, noQuote)
	if err != nil {
		return errors.Wrap(err, "queueing deliveries")
	}
	return m.deliver(chat, deliveries)
}

func (m Monitor) resumeDeliveries(chat db.Chat) error {
	deliveries, err := db.PendingDeliveries(m.db, chat.ID)
	if err != nil {
		return errors.Wrap(err, "loading pending deliveries")
	}
	return m.deliver(chat, deliveries)
}

func (m Monitor) deliver(chat db.Chat, deliveries []db.Delivery) error {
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
		err := m.bot.ForwardMessages(chat, peer, d.Messages, d.RandomIDs, d.NoQuote)
		if err == nil {
			err = db.CompleteDelivery(m.db, d)
		}
		if err != nil {
			failures = append(failures, errors.Wrapf(err, "forwarding %d/%d to %s", chat.ID, d.Messages[0].ID, d.Destination))
		}
	}
	return errors.Join(failures...)
}
