package monitor

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

var errDeferred = errors.New("telegram method cooling down")

// Monitor work is durable. Defer a throttled method until its deadline instead
// of tying up the worker (and its watchdog) sleeping inside a Telegram call.
type monitorRPC struct {
	next     tg.Invoker
	mu       sync.Mutex
	until    map[reflect.Type]time.Time
	slowMode map[string]time.Time
}

func newMonitorRPC(next tg.Invoker) *monitorRPC {
	return &monitorRPC{next: next, until: make(map[reflect.Type]time.Time), slowMode: make(map[string]time.Time)}
}

func (r *monitorRPC) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	method := reflect.TypeOf(input)
	var destination string
	if forward, ok := input.(*tg.MessagesForwardMessagesRequest); ok {
		destination = destinationKey(forward.ToPeer)
	}
	r.mu.Lock()
	until := r.until[method]
	if slow := r.slowMode[destination]; slow.After(until) {
		until = slow
	}
	r.mu.Unlock()
	if time.Now().Before(until) {
		return errDeferred
	}

	// Keep the waiter's short transient retries, but let the next pass handle
	// longer waits. A queued retry would also hold up live work of this type.
	ctx = floodwait.WithPolicy(ctx, floodwait.Policy{MaxWait: time.Second})
	err := r.next.Invoke(ctx, input, output)
	if err == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if wait, limited := tgerr.AsFloodWait(err); limited {
		deadline := time.Now().Add(max(time.Second, wait))
		if deadline.After(r.until[method]) {
			r.until[method] = deadline
		}
		return errDeferred
	}
	// The waiter's per-request limit also applies to slow mode. Only that
	// destination must wait; the other pending deliveries can still go out.
	if slow, ok := tgerr.AsType(err, "SLOWMODE_WAIT"); ok && destination != "" {
		r.slowMode[destination] = time.Now().Add(time.Duration(slow.Argument) * time.Second)
		return errDeferred
	}
	return err
}

// An unrelated failure in a joined batch must still count toward escalation.
func onlyDeferred(err error) bool {
	type batchError interface {
		error
		Unwrap() []error
	}
	batch, ok := errors.AsType[batchError](err)
	if !ok {
		return errors.Is(err, errDeferred)
	}
	parts := batch.Unwrap()
	for _, part := range parts {
		if !onlyDeferred(part) {
			return false
		}
	}
	return len(parts) > 0
}
