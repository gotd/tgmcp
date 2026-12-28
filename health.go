package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-faster/errors"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const (
	// defaultCallTimeout is how long a tool call waits for Telegram to answer
	// one request. It has to stay under the timeout of the MCP client, which
	// otherwise reports its own error and hides the reason.
	defaultCallTimeout = 30 * time.Second
	// reconnectWait caps that wait when the connection is already known to be
	// down, so a call made while offline fails fast.
	reconnectWait = 10 * time.Second
	// methodToolsCall is the MCP method that runs a tool.
	methodToolsCall = "tools/call"
)

type toolCallKey struct{}

// markToolCalls is the MCP middleware that marks the context of a tool call,
// so the request deadline applies to tools and not to background work: the
// updates manager has to be free to wait out an outage.
func markToolCalls() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == methodToolsCall {
				ctx = context.WithValue(ctx, toolCallKey{}, true)
			}

			return next(ctx, method, req)
		}
	}
}

func isToolCall(ctx context.Context) bool {
	v, _ := ctx.Value(toolCallKey{}).(bool)

	return v
}

// tgHealth tracks the primary Telegram connection, to tell a caller why a
// request was not answered.
type tgHealth struct {
	now func() time.Time

	mu sync.Mutex
	// known is false until the client reports the first state.
	known bool
	state telegram.ConnectionState
	since time.Time
	// readyGen counts the times the connection became ready.
	readyGen   uint64
	lastErr    string
	lastAnswer time.Time
}

func newTGHealth() *tgHealth {
	return &tgHealth{now: time.Now}
}

// onState implements [telegram.Options.OnConnectionStateEvent].
func (h *tgHealth) onState(e telegram.ConnectionStateEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.known = true
	h.state = e.State
	h.since = h.now()
	if e.State == telegram.ConnectionStateReady {
		h.readyGen++
	}
}

// onDead implements [telegram.Options.OnConnDead].
func (h *tgHealth) onDead(e telegram.ConnDeadEvent) {
	if e.Kind != telegram.ConnKindPrimary || e.Err == nil {
		return
	}

	// The cause is the last part of gotd's wrap chain, and the only part that
	// means something to a caller.
	msg := e.Err.Error()
	if i := strings.LastIndex(msg, ": "); i >= 0 && len(msg) > 120 {
		msg = msg[i+2:]
	}

	h.mu.Lock()
	h.lastErr = msg
	h.mu.Unlock()
}

func (h *tgHealth) answered() {
	h.mu.Lock()
	h.lastAnswer = h.now()
	h.mu.Unlock()
}

// healthSnapshot is the connection as seen at one moment.
type healthSnapshot struct {
	Ready      bool
	State      string
	For        time.Duration
	LastErr    string
	LastAnswer time.Duration
	Answered   bool

	readyGen uint64
}

func (h *tgHealth) snapshot() healthSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()

	s := healthSnapshot{
		State:    "not connected yet",
		LastErr:  h.lastErr,
		readyGen: h.readyGen,
	}
	now := h.now()
	if h.known {
		s.Ready = h.state == telegram.ConnectionStateReady
		s.State = h.state.String()
		s.For = now.Sub(h.since)
	}
	if !h.lastAnswer.IsZero() {
		s.Answered = true
		s.LastAnswer = now.Sub(h.lastAnswer)
	}

	return s
}

// String describes the connection for an error message.
func (s healthSnapshot) String() string {
	var b strings.Builder
	b.WriteString("connection ")
	b.WriteString(s.State)
	if s.For > 0 {
		fmt.Fprintf(&b, " for %s", s.For.Round(time.Second))
	}
	if s.Answered {
		fmt.Fprintf(&b, ", last answer from Telegram %s ago", s.LastAnswer.Round(time.Second))
	} else {
		b.WriteString(", no answer from Telegram since start")
	}
	if !s.Ready && s.LastErr != "" {
		b.WriteString(", last connection error: ")
		b.WriteString(s.LastErr)
	}

	return b.String()
}

// telegramTimeoutError says that Telegram did not answer a request in time.
type telegramTimeoutError struct {
	Method string
	Waited time.Duration
	// Sent is false when there was no connection to send the request over for
	// the whole wait, so it is known not to have reached Telegram.
	Sent   bool
	Health healthSnapshot
}

func (e *telegramTimeoutError) Error() string {
	if !e.Sent {
		return fmt.Sprintf(
			"no connection to Telegram: %s was not sent after waiting %s (%s). Nothing was changed, the call is safe to retry",
			e.Method, e.Waited, e.Health,
		)
	}

	return fmt.Sprintf(
		"Telegram did not answer %s in %s (%s). The request may still have reached Telegram: "+
			"after a send or an edit, check the chat before retrying, or the message can be sent twice",
		e.Method, e.Waited, e.Health,
	)
}

// Is makes the error match [context.DeadlineExceeded].
func (e *telegramTimeoutError) Is(target error) bool {
	return target == context.DeadlineExceeded
}

// middleware bounds every request of a tool call and names the reason when
// the bound is hit.
//
// gotd waits for a reconnect for as long as the context lives, and an MCP
// client keeps its context for minutes, so without a bound a call made over a
// dead link hangs until the client gives up with an error of its own. It goes
// last in the chain, so a flood wait or the rate limiter does not count
// towards it.
func (h *tgHealth) middleware(timeout time.Duration) telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			if timeout <= 0 || !isToolCall(ctx) {
				return h.observe(next.Invoke(ctx, input, output))
			}

			before := h.snapshot()
			budget := timeout
			if !before.Ready {
				budget = min(budget, reconnectWait)
			}

			reqCtx, cancel := context.WithTimeout(ctx, budget)
			defer cancel()

			err := h.observe(next.Invoke(reqCtx, input, output))
			if err == nil || ctx.Err() != nil || !errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
				return err
			}
			if _, ok := tgerr.As(err); ok {
				// Answered on the deadline: the answer stands.
				return err
			}

			after := h.snapshot()

			return &telegramTimeoutError{
				Method: telegram.MethodName(input),
				Waited: budget,
				// Requests go out only over a ready connection.
				Sent:   before.Ready || after.readyGen != before.readyGen,
				Health: after,
			}
		}
	})
}

// observe records that Telegram answered, with a result or an RPC error.
func (h *tgHealth) observe(err error) error {
	if err == nil {
		h.answered()
	} else if _, ok := tgerr.As(err); ok {
		h.answered()
	}

	return err
}
