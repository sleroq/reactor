package main

import (
	"context"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

func TestSourceDeletionEvents(t *testing.T) {
	database, err := db.SetupDBAt(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	dispatcher := tg.NewUpdateDispatcher()
	registerSourceUpdates(dispatcher, []tg.InputPeerChannel{{ChannelID: 10}}, database, cancel)
	for _, chat := range []int64{10, 20} {
		reply := &tg.Message{ID: 2, ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 1}}
		if _, err := db.SaveMessage(reply, chat, database); err != nil {
			t.Fatal(err)
		}
		u := &tg.UpdateDeleteChannelMessages{ChannelID: chat, Messages: []int{2}}
		if err := dispatcher.Handle(ctx, &tg.UpdateShort{Update: u}); err != nil {
			t.Fatal(err)
		}
		replies, err := db.GetReplies(database, chat, 1)
		if err != nil || (len(replies) == 0) != (chat == 10) {
			t.Fatalf("chat %d replies: %+v, %v", chat, replies, err)
		}
	}
}

func TestCommandName(t *testing.T) {
	tests := map[string]struct {
		text, username, want string
	}{
		"short":              {text: "/e", want: "e"},
		"short mention":      {text: "/E@Bot", username: "bot", want: "e"},
		"explain":            {text: "/explain", want: "explain"},
		"explain mention":    {text: "/explain@bot", username: "Bot", want: "explain"},
		"wrong mention":      {text: "/e@other", username: "bot"},
		"rating":             {text: "/r", want: "r"},
		"rating bot mention": {text: "/r@ReactorBot", username: "reactorbot", want: "r"},
		"help":               {text: "/help", want: "help"},
		"help bot mention":   {text: "/help@ReactorBot", username: "reactorbot", want: "help"},
		"other bot":          {text: "/help@OtherBot", username: "reactorbot"},
		"unknown":            {text: "/start", username: "reactorbot"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if got := commandName(test.text, test.username); got != test.want {
				t.Errorf("commandName(%q, %q) = %q, want %q", test.text, test.username, got, test.want)
			}
		})
	}
}
