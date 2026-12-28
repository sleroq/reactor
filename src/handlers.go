package main

import (
	"cmp"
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
		msg, chatID := sourceMessage(u.Message, sources)
		if msg == nil {
			return nil
		}
		_, err := db.SaveMessage(msg, chatID, database)
		if err != nil {
			cancel(errors.Errorf("store live message: %w", err))
		}
		return err
	})

	dispatcher.OnEditChannelMessage(func(_ context.Context, _ tg.Entities, u *tg.UpdateEditChannelMessage) error {
		msg, chatID := sourceMessage(u.Message, sources)
		if msg == nil {
			return nil
		}
		err := db.UpdateMessageBody(database, db.Message{ChatID: chatID, ID: msg.ID, Body: msg.Message})
		if err != nil {
			cancel(errors.Errorf("store live edit: %w", err))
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
	case "help":
		return h.bot.ReplyHelp(ctx, &tg.InputPeerChannel{
			ChannelID:  p.Channel.ID,
			AccessHash: p.Channel.AccessHash,
		}, msg.ID)
	}

	return h.listCmd(ctx, msg, p.Channel, options.Env.AdminIDs, command)
}

func (h commandHandler) listCmd(ctx context.Context, msg *tg.Message, group *tg.Channel, admins []int64, command string) error {
	var text []styling.StyledTextOption
	var err error
	switch command {
	case "ql", "qla", "qlr":
		text, err = h.quoteListCmd(ctx, msg, group, admins, command)
	case "il", "ia", "ir":
		text, err = h.ignoreListCmd(ctx, msg, group, admins, command)
	}
	if err != nil || len(text) == 0 {
		return err
	}
	return h.bot.ReplyStyled(ctx, group.AsInputPeer(), msg.ID, text...)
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
			return h.bot.ReplyStyled(ctx, peer, msg.ID, formatRating(rating, threshold))
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return h.bot.ReplyToPeer(ctx, peer, msg.ID, "404")
	}
	return errors.Errorf("getting message rating: %w", err)
}

func isGroupAdmin(msg *tg.Message, group *tg.Channel, admins []int64) bool {
	sender, ok := msg.FromID.(*tg.PeerUser)
	return group.Megagroup && ok && slices.Contains(admins, sender.UserID)
}

func (h commandHandler) quoteListCmd(ctx context.Context, msg *tg.Message, group *tg.Channel, admins []int64, command string) ([]styling.StyledTextOption, error) {
	if !isGroupAdmin(msg, group, admins) {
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

func (h commandHandler) ignoreListCmd(ctx context.Context, msg *tg.Message, group *tg.Channel, admins []int64, command string) ([]styling.StyledTextOption, error) {
	if !isGroupAdmin(msg, group, admins) {
		return nil, nil
	}
	if command != "il" {
		text, err := h.updateIgnoreList(ctx, group, msg, command == "ia")
		return []styling.StyledTextOption{styling.Plain(text)}, err
	}
	users, err := db.IgnoredUsers(h.database)
	if err != nil {
		return nil, errors.Errorf("loading ignore list: %w", err)
	}
	if len(users) == 0 {
		return []styling.StyledTextOption{styling.Plain("Ignore list is empty.")}, nil
	}
	text := []styling.StyledTextOption{styling.Bold("Ignore list")}
	for _, user := range users {
		name := cmp.Or(user.Name, user.Username, "User")
		label := styling.Plain(name)
		if user.Username != "" {
			label = styling.TextURL(name, "https://t.me/"+user.Username)
		}
		text = append(text, styling.Plain("\n- "), label, styling.Plain("  "), styling.Code(strconv.FormatInt(user.ID, 10)))
	}
	return text, nil
}

func (h commandHandler) updateIgnoreList(ctx context.Context, group *tg.Channel, msg *tg.Message, add bool) (string, error) {
	user, err := h.ignoreTarget(ctx, group, msg)
	if err != nil {
		return "", err
	}
	if user.ID <= 0 {
		return "Reply to a user or bot in this supergroup, or provide a positive numeric user ID.", nil
	}
	if err := db.SetUserIgnored(h.database, user, add); err != nil {
		return "", errors.Errorf("updating ignore list: %w", err)
	}
	if h.watcher != nil {
		if err := h.watcher.RerateUser(user.ID); err != nil {
			h.logger.Warnw("Could not rerate affected posts", "user", user.ID, "error", err)
		}
	}
	if add {
		return fmt.Sprintf("User %d is now ignored for scoring.", user.ID), nil
	}
	return fmt.Sprintf("User %d is no longer ignored.", user.ID), nil
}

func (h commandHandler) ignoreTarget(ctx context.Context, group *tg.Channel, msg *tg.Message) (db.IgnoredUser, error) {
	parts := strings.Fields(msg.Message)
	if len(parts) == 2 {
		id, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			id = 0
		}
		return db.IgnoredUser{ID: id}, nil
	}
	reply, ok := msg.ReplyTo.(*tg.MessageReplyHeader)
	if len(parts) > 2 || !ok || reply.ReplyToMsgID == 0 || reply.ReplyToPeerID != nil {
		return db.IgnoredUser{}, nil
	}
	post, err := db.GetMessage(h.database, group.ID, reply.ReplyToMsgID)
	if errors.Is(err, sql.ErrNoRows) {
		return db.IgnoredUser{}, nil
	}
	if err != nil {
		return db.IgnoredUser{}, errors.Errorf("loading replied-to message: %w", err)
	}
	return h.ignoredSender(ctx, group, post), nil
}

func (h commandHandler) ignoredSender(ctx context.Context, group *tg.Channel, post db.Message) db.IgnoredUser {
	user := db.IgnoredUser{ID: post.UserID}
	if user.ID <= 0 || h.bot == nil {
		return user
	}
	sender, err := h.bot.MessageSender(ctx, group, post.ID, user.ID)
	if err != nil {
		h.logger.Warnw("Could not load sender details", "user", user.ID, "error", err)
	} else if sender != nil {
		user.Name = strings.TrimSpace(sender.FirstName + " " + sender.LastName)
		user.Username = sender.Username
	}
	return user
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
	return canonicalCommand(command)
}

func canonicalCommand(command string) string {
	switch command {
	case "/r", "/e", "/explain", "/help":
		return command[1:]
	case "/ignorelist", "/il":
		return "il"
	case "/ignore", "/ignoreadd", "/ia":
		return "ia"
	case "/unignore", "/ignoreremove", "/ir":
		return "ir"
	case "/quotelist", "/ql":
		return "ql"
	case "/quotelistadd", "/qla":
		return "qla"
	case "/quotelistremove", "/qlr":
		return "qlr"
	}
	return ""
}
