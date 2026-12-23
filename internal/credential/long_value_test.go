package credential

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/netguard"
)

// An outbound webhook's url_credential stores a whole URL, up to 2048
// characters with its signed query (RFC HX). The store must give it back byte
// for byte.
func TestEngine_AWholeSignedURLRoundTrips(t *testing.T) {
	e := newEngine(t, testKey(1))
	ctx := netguard.WithPinnable(context.Background())
	head := "https://flows.example.com:443/workflows/x/invoke?sp=%2Ftriggers%2Fmanual%2Frun&sig="
	urls := []string{"https://flows.example.com"}
	for _, n := range []int{500, 2048} {
		value := head + strings.Repeat("s", n-len(head))
		if _, err := e.PutInline(ctx, Identity{TenantID: "acme", Scope: "tenant", Name: "hook"}, value, nil, &urls, nil); err != nil {
			t.Fatalf("%d characters: %v", n, err)
		}
		res, found, err := e.ResolveFor(ctx, "acme", "", "", "hook", "https://flows.example.com")
		if err != nil || !found || res.Value != value {
			t.Fatalf("%d characters: found=%v err=%v, %d characters came back", n, found, err, len(res.Value))
		}
	}
}
