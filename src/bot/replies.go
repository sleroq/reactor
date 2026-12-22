package bot

import (
	"context"
	_ "embed"
	"fmt"
	"strconv"
	"strings"

	"github.com/go-faster/errors"
	"github.com/gotd/td/telegram/message"
	"github.com/gotd/td/telegram/message/styling"
	"github.com/gotd/td/tg"
)

//go:embed help.ogg
var helpVoice []byte

func (b *Bot) Reply(ctx context.Context, e tg.Entities, u *tg.UpdateNewChannelMessage, text string) error {
	sender := message.NewSender(b.api)
	_, err := sender.Reply(e, u).Text(ctx, text)
	if err != nil {
		return errors.Errorf("sending reply: %w", err)
	}
	return nil
}

func (b *Bot) ReplyToPeer(ctx context.Context, peer tg.InputPeerClass, replyID int, text string) error {
	sender := message.NewSender(b.api)
	_, err := sender.To(peer).CloneBuilder().Reply(replyID).Text(ctx, text)
	if err != nil {
		return errors.Errorf("sending reply: %w", err)
	}
	return nil
}

func (b *Bot) ReplyRating(ctx context.Context, peer tg.InputPeerClass, replyID, current, threshold int) error {
	sender := message.NewSender(b.api)
	_, err := sender.To(peer).CloneBuilder().Reply(replyID).StyledText(
		ctx,
		styling.Bold(strconv.Itoa(current)),
		styling.Plain(fmt.Sprintf(" / %d", threshold)),
	)
	if err != nil {
		return errors.Errorf("sending rating reply: %w", err)
	}
	return nil
}

func (b *Bot) ReplyExplain(ctx context.Context, peer tg.InputPeerClass, replyID int, text string) error {
	header, body, _ := strings.Cut(text, "\n")
	sender := message.NewSender(b.api)
	_, err := sender.To(peer).CloneBuilder().Reply(replyID).StyledText(
		ctx,
		styling.Bold(header),
		styling.Plain("\n"+body),
	)
	if err != nil {
		return errors.Errorf("sending rating explanation: %w", err)
	}
	return nil
}

func (b *Bot) ReplyHelp(ctx context.Context, peer tg.InputPeerClass, replyID int) error {
	sender := message.NewSender(b.api)
	_, err := sender.To(peer).CloneBuilder().Reply(replyID).Upload(message.FromBytes("help.ogg", helpVoice)).Voice(ctx)
	if err != nil {
		return errors.Errorf("sending help voice message: %w", err)
	}
	return nil
}
