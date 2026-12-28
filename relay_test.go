package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
)

// stalledUpdatesAPI answers getState and then never answers getDifference,
// like a link that died with the request in flight.
type stalledUpdatesAPI struct {
	entered chan struct{}
	once    sync.Once
}

func (a *stalledUpdatesAPI) UpdatesGetState(context.Context) (*tg.UpdatesState, error) {
	return &tg.UpdatesState{Pts: 1, Qts: 1, Date: 1, Seq: 1}, nil
}

func (a *stalledUpdatesAPI) UpdatesGetDifference(
	ctx context.Context, _ *tg.UpdatesGetDifferenceRequest,
) (tg.UpdatesDifferenceClass, error) {
	a.once.Do(func() { close(a.entered) })
	<-ctx.Done()

	return nil, ctx.Err()
}

func (a *stalledUpdatesAPI) UpdatesGetChannelDifference(
	ctx context.Context, _ *tg.UpdatesGetChannelDifferenceRequest,
) (tg.UpdatesChannelDifferenceClass, error) {
	<-ctx.Done()

	return nil, ctx.Err()
}

// handleAll plays the read loop of a connection: it calls the handler from n
// goroutines with a context that outlives the connection, as gotd does, and
// reports whether all of them returned.
func handleAll(h telegram.UpdateHandler, n int) bool {
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			_ = h.Handle(context.Background(), &tg.UpdatesTooLong{})
		})
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return true
	case <-time.After(2 * time.Second):
		return false
	}
}

// TestRelayNeverBlocksConnection reproduces the stall behind the hung tool
// calls: the updates manager waits for getDifference and stops taking updates,
// and a read loop that waits on it can never be torn down for a reconnect.
func TestRelayNeverBlocksConnection(t *testing.T) {
	api := &stalledUpdatesAPI{entered: make(chan struct{})}
	mgr := updates.New(updates.Config{
		Handler: telegram.UpdateHandlerFunc(func(context.Context, tg.UpdatesClass) error {
			return nil
		}),
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() { _ = mgr.Run(ctx, api, 1, updates.AuthOptions{}) }()
	<-api.entered

	relay := newUpdateRelay(mgr, zap.NewNop())
	go func() { _ = relay.Run(ctx) }()

	// Well past the manager's queue of ten.
	require.True(t, handleAll(relay, 64), "relay blocked the read loop")

	// The premise: without the relay the same calls do not return. If this
	// starts failing, gotd no longer blocks and the relay can go.
	require.False(t, handleAll(mgr, 64), "manager no longer blocks: the relay is not needed")
}

func TestRelayDeliversInOrder(t *testing.T) {
	var (
		mu  sync.Mutex
		got []int
	)
	all := make(chan struct{})
	next := telegram.UpdateHandlerFunc(func(_ context.Context, u tg.UpdatesClass) error {
		mu.Lock()
		defer mu.Unlock()

		got = append(got, u.(*tg.UpdateShort).Date)
		if len(got) == 100 {
			close(all)
		}

		return nil
	})

	relay := newUpdateRelay(next, zap.NewNop())
	for i := range 100 {
		require.NoError(t, relay.Handle(context.Background(), &tg.UpdateShort{Date: i}))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() { _ = relay.Run(ctx) }()

	select {
	case <-all:
	case <-time.After(2 * time.Second):
		t.Fatal("updates were not delivered")
	}

	mu.Lock()
	defer mu.Unlock()

	for i, v := range got {
		require.Equal(t, i, v)
	}
}

func TestRelayOverflowAsksForDifference(t *testing.T) {
	relay := newUpdateRelay(nil, zap.NewNop())
	for i := range updateRelayCap + 5 {
		require.NoError(t, relay.Handle(context.Background(), &tg.UpdateShort{Date: i}))
	}

	for i := range updateRelayCap {
		u, ok := relay.pop()
		require.True(t, ok)
		require.Equal(t, i, u.(*tg.UpdateShort).Date)
	}

	// What was dropped is recovered by the manager, once.
	u, ok := relay.pop()
	require.True(t, ok)
	require.IsType(t, &tg.UpdatesTooLong{}, u)

	_, ok = relay.pop()
	require.False(t, ok)
}
