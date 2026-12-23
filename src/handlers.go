package main

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/go-faster/errors"
	"github.com/gotd/contrib/pebble"
	"github.com/gotd/contrib/storage"
	"github.com/gotd/td/telegram/message/styling"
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
	msg, chatID := sourceMessage(message, sources)
	if msg == nil {
		return nil
	}
	_, err := db.SaveMessage(msg, chatID, database)
	return err
}

func sourceMessage(message tg.MessageClass, sources []tg.InputPeerChannel) (*tg.Message, int64) {
	msg, ok := message.(*tg.Message)
	if !ok {
		return nil, 0
	}
	peer, ok := msg.PeerID.(*tg.PeerChannel)
	if !ok || !monitorsChannel(sources, peer.ChannelID) {
		return nil, 0
	}
	return msg, peer.ChannelID
}

type commandHandler struct {
	peerDB   *pebble.PeerStorage
	database *sql.DB
	logger   *zap.SugaredLogger
	watcher  *monitor.Monitor
	bot      *bot.Bot
	username string
}

func (h commandHandler) handle(ctx context.Context, update tg.MessageClass, options Options, logger *zap.SugaredLogger) error {
	msg, _ := sourceMessage(update, options.ChatsToMonitor)
	if msg == nil {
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

	switch command {
	case "r", "e", "explain":
		return h.ratingCmd(ctx, msg, p.Channel, logger, command != "r")
	case "ql", "qla", "qlr":
		text, err := h.quoteListCmd(ctx, msg, p.Channel, options.Env.AdminIDs, command)
		if err != nil || len(text) == 0 {
			return err
		}
		return h.bot.ReplyStyled(ctx, p.Channel.AsInputPeer(), msg.ID, text...)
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
			return h.bot.ReplyStyled(ctx, peer, msg.ID, formatExplanation(detail, channel.Username)...)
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

func (h commandHandler) quoteListCmd(ctx context.Context, msg *tg.Message, group *tg.Channel, admins []int64, command string) ([]styling.StyledTextOption, error) {
	sender, ok := msg.FromID.(*tg.PeerUser)
	if !group.Megagroup || !ok || !slices.Contains(admins, sender.UserID) {
		return nil, nil
	}
	if command != "ql" {
		text, err := h.updateQuoteList(ctx, group, msg.ReplyTo, command == "qla")
		return []styling.StyledTextOption{styling.Plain(text)}, err
	}
	channels, err := db.QuotedChannels(h.database)
	if err != nil {
		return nil, errors.Errorf("loading quote list: %w", err)
	}
	return formatQuoteList(channels), nil
}

func formatQuoteList(channels []db.QuoteChannel) []styling.StyledTextOption {
	if len(channels) == 0 {
		return []styling.StyledTextOption{styling.Plain("Quote list is empty.")}
	}
	text := []styling.StyledTextOption{styling.Bold("Quote list")}
	for _, c := range channels {
		text = append(text, styling.Plain("\n- "))
		switch {
		case c.Username != "":
			text = append(text, styling.TextURL(c.Title, "https://t.me/"+c.Username))
		case c.Title != "":
			text = append(text, styling.Plain(c.Title))
		default:
			text = append(text, styling.Plain("Channel"))
		}
		text = append(text, styling.Plain("  "), styling.Code(strconv.FormatInt(c.ID, 10)))
	}
	return text
}

func (h commandHandler) updateQuoteList(ctx context.Context, group *tg.Channel, target tg.MessageReplyHeaderClass, add bool) (string, error) {
	const usage = "Reply to a forwarded channel post in this supergroup."
	reply, ok := target.(*tg.MessageReplyHeader)
	if !ok || reply.ReplyToMsgID == 0 || reply.ReplyToPeerID != nil {
		return usage, nil
	}
	post, err := db.GetMessage(h.database, group.ID, reply.ReplyToMsgID)
	if errors.Is(err, sql.ErrNoRows) {
		return "Post not found. Forward it here and try again.", nil
	}
	if err != nil {
		return "", errors.Errorf("loading forwarded post: %w", err)
	}
	if post.FwdFromChannel == 0 {
		return usage, nil
	}
	channel := db.QuoteChannel{ID: post.FwdFromChannel}
	if add {
		channel = h.quoteChannel(ctx, group, post)
	}
	if err := db.SetChannelQuoted(h.database, channel, add); err != nil {
		return "", errors.Errorf("updating quote list: %w", err)
	}
	if add {
		return fmt.Sprintf("Channel %d is on the quote list.", post.FwdFromChannel), nil
	}
	return fmt.Sprintf("Channel %d is not on the quote list.", post.FwdFromChannel), nil
}

func (h commandHandler) quoteChannel(ctx context.Context, group *tg.Channel, post db.Message) db.QuoteChannel {
	channel := db.QuoteChannel{ID: post.FwdFromChannel}
	origin, err := h.bot.ForwardOrigin(ctx, group, post.ID, channel.ID)
	if err != nil {
		h.logger.Warnw("Could not load forwarded channel details", "channel", channel.ID, "error", err)
	} else if origin != nil {
		channel.Title, channel.Username = origin.Title, origin.Username
	}
	return channel
}

func commandName(text, username string) string {
	parts := strings.Fields(text)
	if len(parts) == 0 {
		return ""
	}

	command, mention, addressed := strings.Cut(strings.ToLower(parts[0]), "@")
	if addressed && (username == "" || mention != strings.ToLower(username)) {
		return ""
	}
	switch command {
	case "/r", "/e", "/explain", "/help":
		return command[1:]
	case "/quotelist", "/ql":
		return "ql"
	case "/quotelistadd", "/qla":
		return "qla"
	case "/quotelistremove", "/qlr":
		return "qlr"
	}
	return ""
}
