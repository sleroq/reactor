package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/go-faster/errors"
	"github.com/gotd/contrib/pebble"
	"github.com/gotd/contrib/storage"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/bot"
	"github.com/sleroq/reactor/src/db"
	"github.com/sleroq/reactor/src/monitor"
	"go.uber.org/zap"
)

func registerSourceUpdates(dispatcher tg.UpdateDispatcher, sources []tg.InputPeerChannel, database *sql.DB, cancel context.CancelCauseFunc) {
	dispatcher.OnNewChannelMessage(func(_ context.Context, _ tg.Entities, u *tg.UpdateNewChannelMessage) error {
		err := ChannelMessageHandler(u.Message, sources, database)
		if err != nil {
			cancel(errors.Errorf("store live message: %w", err))
		}
		return err
	})

	dispatcher.OnDeleteChannelMessages(func(_ context.Context, _ tg.Entities, u *tg.UpdateDeleteChannelMessages) error {
		if !monitorsChannel(sources, u.ChannelID) {
			return nil
		}
		err := db.DeleteMessages(database, u.ChannelID, u.Messages)
		if err != nil {
			cancel(errors.Errorf("store live deletions: %w", err))
		}
		return err
	})
}

func ChannelMessageHandler(message tg.MessageClass, sources []tg.InputPeerChannel, database *sql.DB) error {
	msg, ok := message.(*tg.Message)
	if !ok {
		return nil
	}
	peer, ok := msg.PeerID.(*tg.PeerChannel)
	if !ok || !monitorsChannel(sources, peer.ChannelID) {
		return nil
	}
	_, err := db.SaveMessage(msg, peer.ChannelID, database)
	return err
}

type commandHandler struct {
	peerDB   *pebble.PeerStorage
	watcher  *monitor.Monitor
	bot      *bot.Bot
	username string
}

func (h commandHandler) handle(ctx context.Context, update tg.MessageClass, options Options, logger *zap.SugaredLogger) error {
	msg, ok := update.(*tg.Message)
	if !ok {
		return nil
	}

	command := commandName(msg.Message, h.username)
	if command == "" {
		return nil
	}
	logger.Infow("Handling command", "command", command, "text", msg.Message, "peer", fmt.Sprintf("%T", msg.GetPeerID()))

	p, err := storage.FindPeer(ctx, h.peerDB, msg.GetPeerID())
	if err != nil {
		return errors.Errorf("finding peer: %w", err)
	}

	if p.Channel == nil {
		return nil
	}

	if !monitorsChannel(options.ChatsToMonitor, p.Channel.ID) {
		return nil
	}

	switch command {
	case "r", "e", "explain":
		return h.ratingCmd(ctx, msg, p.Channel, logger, command != "r")
	case "help":
		return h.bot.ReplyHelp(ctx, &tg.InputPeerChannel{
			ChannelID:  p.Channel.ID,
			AccessHash: p.Channel.AccessHash,
		}, msg.ID)
	}

	return nil
}

func monitorsChannel(chats []tg.InputPeerChannel, channelID int64) bool {
	for _, chat := range chats {
		if chat.ChannelID == channelID {
			return true
		}
	}

	return false
}

func (h commandHandler) ratingCmd(ctx context.Context, msg *tg.Message, channel *tg.Channel, logger *zap.SugaredLogger, explain bool) error {
	if msg.ReplyTo == nil {
		return nil
	}

	var reply *tg.MessageReplyHeader
	switch v := msg.ReplyTo.(type) {
	case *tg.MessageReplyHeader: // messageReplyHeader#a6d57763
		reply = v
	case *tg.MessageReplyStoryHeader:
		logger.Debugw("Ignoring rating command replying to a story", "story_id", v.StoryID)
		return nil
	default:
		return fmt.Errorf("unexpected reply type: %T", v)
	}

	if reply.ReplyToMsgID == 0 {
		return nil
	}
	peer := &tg.InputPeerChannel{ChannelID: channel.ID, AccessHash: channel.AccessHash}
	var err error
	if explain {
		var detail monitor.RatingExplanation
		detail, err = h.watcher.ExplainMessageRating(ctx, channel.ID, reply.ReplyToMsgID)
		if err == nil {
			return h.bot.ReplyExplain(ctx, peer, msg.ID, formatExplanation(detail, channel.Username)...)
		}
	} else {
		var rating, threshold int
		rating, threshold, err = h.watcher.MessageRating(ctx, channel.ID, reply.ReplyToMsgID)
		if err == nil {
			return h.bot.ReplyRating(ctx, peer, msg.ID, rating, threshold)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return h.bot.ReplyToPeer(ctx, peer, msg.ID, "404")
	}
	return errors.Errorf("getting message rating: %w", err)
}

func commandName(text, username string) string {
	parts := strings.Fields(text)
	if len(parts) == 0 {
		return ""
	}

	command := strings.ToLower(parts[0])
	for _, name := range []string{"r", "e", "explain", "help"} {
		if command == "/"+name || username != "" && command == "/"+name+"@"+strings.ToLower(username) {
			return name
		}
	}

	return ""
}
