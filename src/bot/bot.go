package bot

import "github.com/gotd/td/tg"

// Bot is the Telegram adapter used by the monitor and command handlers.
type Bot struct {
	api        *tg.Client
	emojiCache *customEmojiCache
}

func New(api *tg.Client) *Bot {
	return &Bot{
		api:        api,
		emojiCache: newCustomEmojiCache(),
	}
}
