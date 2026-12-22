package monitor

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"
)

func TestSlowModeIsDestinationSpecific(t *testing.T) {
	calls := 0
	rpc := newMonitorRPC(telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
		calls++
		if calls == 1 {
			return tgerr.New(420, "SLOWMODE_WAIT_90")
		}
		return nil
	}))
	req := &tg.MessagesForwardMessagesRequest{ToPeer: &tg.InputPeerChannel{ChannelID: 10}}
	for range 2 {
		if err := rpc.Invoke(t.Context(), req, nil); !errors.Is(err, errDeferred) {
			t.Fatalf("slow mode not respected: %v", err)
		}
	}
	req.ToPeer = &tg.InputPeerChannel{ChannelID: 20}
	if err := rpc.Invoke(t.Context(), req, nil); err != nil || calls != 2 {
		t.Fatalf("unrelated destination: calls=%d err=%v", calls, err)
	}
}

func TestFloodWaitDefersOnlyLimitedMethod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		waiter := floodwait.NewWaiter()
		rpc := newMonitorRPC(waiter.Handle(telegram.InvokeFunc(func(_ context.Context, in bin.Encoder, _ bin.Decoder) error {
			if _, ok := in.(*tg.MessagesGetMessagesReactionsRequest); ok {
				calls++
				if calls == 1 {
					return tgerr.New(420, "FLOOD_WAIT_130")
				}
			}
			return nil
		})))

		err := waiter.Run(t.Context(), func(ctx context.Context) error {
			m := Monitor{logger: zap.NewNop().Sugar()}
			failures := make(map[int64]int)
			req := &tg.MessagesGetMessagesReactionsRequest{}

			for range 9 {
				err := rpc.Invoke(ctx, req, nil)
				if !errors.Is(err, errDeferred) {
					return errors.Errorf("expected cooldown, got %v", err)
				}
				batch := errors.Join(errors.Errorf("rating: %w", err), errDeferred)
				if fatal := m.checkFailure(10, "rating", failures, batch); fatal != nil {
					return fatal
				}
				if err := rpc.Invoke(ctx, &tg.MessagesGetHistoryRequest{}, nil); err != nil {
					return errors.Errorf("unrelated method blocked: %w", err)
				}
				time.Sleep(passDelay)
			}

			if failures[10] != 0 {
				return errors.Errorf("during wait: failures=%d", failures[10])
			}
			return rpc.Invoke(ctx, req, nil)
		})
		if err != nil || calls != 2 {
			t.Fatalf("after wait: calls=%d err=%v", calls, err)
		}
	})
}
