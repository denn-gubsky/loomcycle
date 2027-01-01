package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// failingAck answers every channel ack with err.
type failingAck struct {
	store.Store
	err error
}

func (f *failingAck) ChannelAck(context.Context, string, string, store.MemoryScope, string, string) error {
	return f.err
}

// TestSubscribeChannel_AFailedAutoAckIsLogged: the batch is still returned when its
// cursor could not be committed, so the caller will receive it again. One warning
// says so, naming the channel and the error and never the message body. A later
// cursor already committed is no fault and logs nothing.
func TestSubscribeChannel_AFailedAutoAckIsLogged(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		warns int
	}{
		{"store fault", errors.New("ack store down"), 1},
		{"a later cursor is committed", store.ErrChannelCursorRegression, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, cleanup := channelFanFixture(t)
			defer cleanup()
			ctx := context.Background()
			if _, err := srv.PublishChannel(ctx, connector.ChannelPublishRequest{Channel: "c1", Payload: json.RawMessage(`{"body":"do-not-log"}`)}); err != nil {
				t.Fatalf("publish: %v", err)
			}
			srv.store = &failingAck{Store: srv.store, err: tc.err}

			var mu sync.Mutex
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil)))
			defer slog.SetDefault(prev)

			res, err := srv.SubscribeChannel(ctx, connector.ChannelSubscribeRequest{Channel: "c1", MaxMessages: 10})
			if err != nil || len(res.Messages) != 1 {
				t.Fatalf("subscribe = %d messages, %v; want the batch despite the failed ack", len(res.Messages), err)
			}

			mu.Lock()
			logs := buf.String()
			mu.Unlock()
			if n := strings.Count(logs, "subscribe auto-ack failed"); n != tc.warns {
				t.Fatalf("auto-ack warnings = %d, want %d; log:\n%s", n, tc.warns, logs)
			}
			if tc.warns > 0 {
				for _, want := range []string{"level=WARN", "channel=c1", "tenant=", "scope=", "ack store down"} {
					if !strings.Contains(logs, want) {
						t.Errorf("warning lacks %q:\n%s", want, logs)
					}
				}
			}
			if strings.Contains(logs, "do-not-log") {
				t.Errorf("the message body was logged:\n%s", logs)
			}
		})
	}
}
