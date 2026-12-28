package main

import (
	"context"
	"testing"
	"time"

	"github.com/go-faster/errors"
	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// deadLink is Telegram that cannot be reached: gotd holds the request until a
// connection comes back or the context ends.
type deadLink struct{}

func (deadLink) Invoke(ctx context.Context, _ bin.Encoder, _ bin.Decoder) error {
	<-ctx.Done()

	return errors.Wrap(ctx.Err(), "wait for reconnect")
}

func toolCtx(t *testing.T) context.Context {
	t.Helper()

	return context.WithValue(t.Context(), toolCallKey{}, true)
}

// guarded returns an API whose requests go through the health middleware.
func guarded(h *tgHealth, timeout time.Duration, next tg.Invoker) *tg.Client {
	return tg.NewClient(h.middleware(timeout).Handle(next))
}

// TestToolCallFailsWhenTelegramIsUnreachable is the report this guards
// against: get_me over a dead link hung until the MCP client gave up.
func TestToolCallFailsWhenTelegramIsUnreachable(t *testing.T) {
	h := newTGHealth()
	h.onState(telegram.ConnectionStateEvent{DC: 2, State: telegram.ConnectionStateConnecting})
	h.onDead(telegram.ConnDeadEvent{Kind: telegram.ConnKindPrimary, Err: errors.New("pong missed")})

	s := &server{api: guarded(h, 50*time.Millisecond, deadLink{})}

	start := time.Now()
	_, _, err := s.handleGetMe(toolCtx(t), nil, getMeInput{})
	require.Less(t, time.Since(start), 2*time.Second, "the call hung")

	var timeout *telegramTimeoutError
	require.ErrorAs(t, err, &timeout)
	require.False(t, timeout.Sent, "there was no connection to send over")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, err.Error(), "no connection to Telegram")
	require.Contains(t, err.Error(), "connection connecting")
	require.Contains(t, err.Error(), "pong missed")
	require.Contains(t, err.Error(), "safe to retry")
}

// A request that went out over a ready connection may have been applied, and
// the caller of a send has to be told so.
func TestTimeoutOnReadyConnectionWarnsAboutDelivery(t *testing.T) {
	h := newTGHealth()
	h.onState(telegram.ConnectionStateEvent{DC: 2, State: telegram.ConnectionStateReady})

	api := guarded(h, 50*time.Millisecond, deadLink{})
	_, err := api.MessagesSendMessage(toolCtx(t), &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerSelf{}})

	var timeout *telegramTimeoutError
	require.ErrorAs(t, err, &timeout)
	require.True(t, timeout.Sent)
	require.Equal(t, "messages.sendMessage", timeout.Method)
	require.Contains(t, err.Error(), "may still have reached Telegram")
}

// A connection that came up during the wait may have carried the request.
func TestTimeoutAfterReconnectWarnsAboutDelivery(t *testing.T) {
	h := newTGHealth()
	h.onState(telegram.ConnectionStateEvent{DC: 2, State: telegram.ConnectionStateDisconnected})

	next := telegram.InvokeFunc(func(ctx context.Context, _ bin.Encoder, _ bin.Decoder) error {
		h.onState(telegram.ConnectionStateEvent{DC: 2, State: telegram.ConnectionStateReady})
		<-ctx.Done()

		return ctx.Err()
	})

	_, err := guarded(h, 50*time.Millisecond, next).UsersGetFullUser(toolCtx(t), &tg.InputUserSelf{})

	var timeout *telegramTimeoutError
	require.ErrorAs(t, err, &timeout)
	require.True(t, timeout.Sent)
}

// Background work, the updates manager above all, waits out an outage.
func TestDeadlineSparesBackgroundRequests(t *testing.T) {
	h := newTGHealth()

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := guarded(h, 20*time.Millisecond, deadLink{}).UpdatesGetState(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.GreaterOrEqual(t, time.Since(start), 300*time.Millisecond)

	var timeout *telegramTimeoutError
	require.False(t, errors.As(err, &timeout))
}

func TestHealthPassesAnswersThrough(t *testing.T) {
	h := newTGHealth()
	h.onState(telegram.ConnectionStateEvent{DC: 2, State: telegram.ConnectionStateReady})
	require.False(t, h.snapshot().Answered)

	rpcErr := tgerr.New(400, "PEER_ID_INVALID")
	next := telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
		return rpcErr
	})

	_, err := guarded(h, time.Second, next).UsersGetFullUser(toolCtx(t), &tg.InputUserSelf{})
	require.True(t, tgerr.Is(err, "PEER_ID_INVALID"))
	// An RPC error is an answer: Telegram is reachable.
	require.True(t, h.snapshot().Answered)
}

// A caller that gave up gets its own error, not a diagnosis of Telegram.
func TestCallerCancellationIsNotATimeout(t *testing.T) {
	h := newTGHealth()

	ctx, cancel := context.WithCancel(toolCtx(t))
	cancel()

	_, err := guarded(h, time.Second, deadLink{}).UsersGetFullUser(ctx, &tg.InputUserSelf{})
	require.ErrorIs(t, err, context.Canceled)

	var timeout *telegramTimeoutError
	require.False(t, errors.As(err, &timeout))
}
