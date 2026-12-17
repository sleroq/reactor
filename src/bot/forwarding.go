package bot

import (
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

func (b *Bot) ForwardMessages(source db.Chat, destination tg.InputPeerClass, messages []db.Message, randomIDs []int64, noQuote bool) error {
	msgIDs := make([]int, 0, len(messages))
	for _, msg := range messages {
		msgIDs = append(msgIDs, msg.ID)
	}

	_, err := b.api.MessagesForwardMessages(b.ctx, &tg.MessagesForwardMessagesRequest{
		Flags:             0,
		Silent:            false,
		Background:        false,
		WithMyScore:       false,
		DropAuthor:        noQuote,
		DropMediaCaptions: false,
		Noforwards:        false,
		FromPeer: &tg.InputPeerChannel{
			ChannelID:  source.ID,
			AccessHash: source.AccessHash,
		},
		ID:           msgIDs,
		RandomID:     randomIDs,
		ToPeer:       destination,
		TopMsgID:     0,
		ScheduleDate: 0,
		SendAs:       nil,
	})
	return err
}
