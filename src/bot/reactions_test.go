package bot

import (
	"context"
	"errors"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/sleroq/reactor/src/db"
)

type messageRPC func(bin.Encoder, bin.Decoder) error

func (f messageRPC) Invoke(_ context.Context, in bin.Encoder, out bin.Decoder) error {
	return f(in, out)
}

func reactionPages(t *testing.T, scenario string) messageRPC {
	calls := 0
	return func(in bin.Encoder, out bin.Decoder) error {
		calls++
		page := out.(*tg.MessagesMessageReactionsList)
		page.Count = 2
		page.Reactions = []tg.MessagePeerReaction{{Date: calls}}

		offset, set := in.(*tg.MessagesGetMessageReactionsListRequest).GetOffset()
		if calls == 1 {
			if set {
				t.Fatal("unexpected initial offset")
			}
			if scenario != "short" {
				page.SetNextOffset("more")
			}
			return nil
		}
		if calls != 2 || !set || offset != "more" {
			t.Fatalf("call %d offset %q, set %v", calls, offset, set)
		}

		switch scenario {
		case "cycle":
			page.SetNextOffset("more")
		case "failure":
			return tgerr.New(400, "CHANNEL_INVALID")
		}
		return nil
	}
}

func TestReactionPagination(t *testing.T) {
	for _, scenario := range []string{"complete", "short", "cycle", "failure"} {
		t.Run(scenario, func(t *testing.T) {
			rpc := reactionPages(t, scenario)
			list, err := New(tg.NewClient(rpc)).GetReactionsList(t.Context(), db.Message{ChatID: 1, ID: 2}, 3)
			if scenario == "complete" {
				if err != nil || len(list.Reactions) != 2 || list.Reactions[1].Date != 2 || list.NextOffset != "" {
					t.Fatalf("list: %+v, %v", list, err)
				}
			} else if err == nil || list != nil || errors.Is(err, db.ErrMessageGone) {
				t.Fatalf("incomplete: %+v, %v", list, err)
			}
		})
	}
}

func TestSingleMessageGone(t *testing.T) {
	rpc := messageRPC(func(bin.Encoder, bin.Decoder) error { return tgerr.New(400, "MSG_ID_INVALID") })
	b := New(tg.NewClient(rpc))
	if _, err := b.GetReactionsList(t.Context(), db.Message{ID: 1}, 2); !errors.Is(err, db.ErrMessageGone) {
		t.Fatalf("reactions: %v", err)
	}
	if _, err := b.GetMessageText(t.Context(), tg.InputChannel{}, 1); !errors.Is(err, db.ErrMessageGone) {
		t.Fatalf("message: %v", err)
	}
	for _, tc := range []struct {
		items []tg.MessageClass
		gone  bool
	}{
		{nil, true},
		{[]tg.MessageClass{&tg.MessageEmpty{ID: 1}}, true},
		{[]tg.MessageClass{&tg.Message{ID: 1}}, false},
	} {
		rpc := messageRPC(func(_ bin.Encoder, out bin.Decoder) error {
			out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesChannelMessages{Messages: tc.items}
			return nil
		})
		_, err := New(tg.NewClient(rpc)).GetMessageText(t.Context(), tg.InputChannel{}, 1)
		if tc.gone != errors.Is(err, db.ErrMessageGone) || !tc.gone && err != nil {
			t.Fatalf("messages: %+v, %v", tc.items, err)
		}
	}
}
