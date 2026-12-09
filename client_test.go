package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

type startupSessionStorage struct {
	session.StorageMemory
	load func(context.Context) error
}

func (s *startupSessionStorage) LoadSession(ctx context.Context) ([]byte, error) {
	return nil, s.load(ctx)
}

func TestTelegramClientRunStartsWaiter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stop := errors.New("stop after startup RPC")
		client := telegramClient{waiter: floodwait.NewWaiter()}
		client.Client = telegram.NewClient(1, "hash", telegram.Options{
			SessionStorage: &startupSessionStorage{
				load: func(ctx context.Context) error {
					_, err := client.API().HelpGetNearestDC(ctx)
					return err
				},
			},
			Middlewares: []telegram.Middleware{
				client.waiter,
				telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
					return func(context.Context, bin.Encoder, bin.Decoder) error {
						return stop
					}
				}),
			},
		})

		err := client.Run(t.Context(), func(context.Context) error {
			return errors.New("unexpected client callback")
		})
		require.ErrorIs(t, err, stop)
	})
}
