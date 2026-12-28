package main

import (
	"context"
	"sync"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"go.uber.org/zap"
)

// updateRelayCap bounds the updates held between the connection and the
// updates manager. A burst past it is dropped and recovered by getDifference.
const updateRelayCap = 1024

// updateRelay hands updates from the connection to the updates manager without
// ever making the connection wait.
//
// gotd calls the update handler from the connection's read loop, and the read
// loop does not finish until every such call has returned. The updates manager
// accepts an update into a queue of ten and blocks past that, for as long as
// its own loop is busy, which includes waiting for getDifference. When the
// link dies with getDifference in flight and more than ten updates queued, the
// read loop waits on the manager, the manager waits for a new connection, and
// the client cannot open one until the read loop is done. Nothing reconnects
// and every tool call hangs. The relay takes the update and returns, so the
// connection can always be torn down and replaced.
type updateRelay struct {
	next telegram.UpdateHandler
	lg   *zap.Logger

	mu      sync.Mutex
	queue   []tg.UpdatesClass
	dropped int
	wake    chan struct{}
}

func newUpdateRelay(next telegram.UpdateHandler, lg *zap.Logger) *updateRelay {
	return &updateRelay{
		next: next,
		lg:   lg,
		wake: make(chan struct{}, 1),
	}
}

// Handle implements [telegram.UpdateHandler]. It never blocks.
func (r *updateRelay) Handle(_ context.Context, u tg.UpdatesClass) error {
	r.mu.Lock()
	if len(r.queue) >= updateRelayCap {
		r.dropped++
	} else {
		r.queue = append(r.queue, u)
	}
	r.mu.Unlock()

	select {
	case r.wake <- struct{}{}:
	default:
	}

	return nil
}

// Run delivers the queued updates, in order, until ctx is done.
func (r *updateRelay) Run(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.wake:
		}

		for {
			u, ok := r.pop()
			if !ok {
				break
			}
			if err := r.next.Handle(ctx, u); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				r.lg.Warn("Handle update", zap.Error(err))
			}
		}
	}
}

// pop returns the next update to deliver. Once the queue is drained after an
// overflow it returns updatesTooLong, which makes the manager fetch what the
// dropped updates carried.
func (r *updateRelay) pop() (tg.UpdatesClass, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.queue) > 0 {
		u := r.queue[0]
		r.queue[0] = nil
		r.queue = r.queue[1:]

		return u, true
	}
	if r.dropped > 0 {
		r.lg.Warn("Update queue overflowed, recovering with getDifference", zap.Int("dropped", r.dropped))
		r.dropped = 0

		return &tg.UpdatesTooLong{}, true
	}

	return nil, false
}
