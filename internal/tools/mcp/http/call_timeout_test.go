package http

import (
	"testing"
	"time"
)

// A server's call_timeout_seconds raises the client's own limit on a request,
// which would otherwise end a longer call at five minutes; a shorter one is
// the pool's to keep, and leaves the handshake its five minutes.
func TestNew_CallTimeoutOnlyRaisesTheClientsLimit(t *testing.T) {
	for _, guarded := range []bool{false, true} {
		for limit, want := range map[time.Duration]time.Duration{
			0:                defaultTimeout,
			time.Second:      defaultTimeout,
			30 * time.Minute: 30 * time.Minute,
		} {
			c, err := New(Config{URL: "https://a.example/mcp", BlockPrivateIPs: guarded, CallTimeout: limit})
			if err != nil {
				t.Fatal(err)
			}
			if c.http.Timeout != want {
				t.Errorf("guarded=%v, call timeout %s: client timeout %s, want %s", guarded, limit, c.http.Timeout, want)
			}
		}
	}
}
