package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IC P5: the MCP side of a document sync binding. A sync may call a tool
// that declares itself destructive (it writes); it may not reach a server the
// tenant has not, or a tool the operator's filter hides; and it reads no more
// than its cap.

func syncToolsFor(c *scriptCaller) *SyncTools {
	pool := NewPool(func(_, name string) (Caller, error) {
		if name != "flights" {
			return nil, errors.New("no such server")
		}
		return c, nil
	}, nil, func(ctx context.Context) string { return tools.RunIdentity(ctx).TenantID })
	cfg := &config.Config{MCPServers: map[string]config.MCPServer{"flights": {Tools: []string{"status", "cancel", "eta"}}}}
	return &SyncTools{Pool: pool, Cfg: cfg, Dynamic: NewDynamicRegistry()}
}

func TestSyncTools_CallsADestructiveToolAndReturnsItsText(t *testing.T) {
	c := &scriptCaller{list: flightsList, result: `{"content":[{"type":"text","text":"Recorded as revision 2."}]}`}
	res, err := syncToolsFor(c).Call(context.Background(), "flights", "cancel", []byte(`{"id":"x"}`), 1<<10)
	if err != nil || res.IsError || res.Text != "Recorded as revision 2." {
		t.Fatalf("call = %+v, %v", res, err)
	}
}

func TestSyncTools_AToolErrorComesBackAsAResult(t *testing.T) {
	c := &scriptCaller{list: flightsList, result: `{"content":[{"type":"text","text":"no match found"}],"isError":true}`}
	res, err := syncToolsFor(c).Call(context.Background(), "flights", "cancel", nil, 1<<10)
	if err != nil || !res.IsError || res.Text != "no match found" {
		t.Fatalf("call = %+v, %v", res, err)
	}
}

func TestSyncTools_RefusesAnUnknownServerAFilteredToolAndAnOversizedAnswer(t *testing.T) {
	c := &scriptCaller{list: flightsList, result: `{"content":[{"type":"text","text":"` + strings.Repeat("x", 2048) + `"}]}`}
	st := syncToolsFor(c)
	if _, err := st.Call(context.Background(), "other", "status", nil, 1<<20); !errors.Is(err, ErrSyncServerUnavailable) {
		t.Fatalf("unknown server = %v", err)
	}
	if _, err := st.Call(context.Background(), "flights", "hidden", nil, 1<<20); !errors.Is(err, ErrSyncServerUnavailable) {
		t.Fatalf("filtered tool = %v", err)
	}
	if len(c.args) != 0 {
		t.Fatalf("a refused call reached the server: %v", c.args)
	}
	if _, err := st.Call(context.Background(), "flights", "status", nil, 1024); !errors.Is(err, ErrSyncResultTooLarge) {
		t.Fatalf("oversized answer = %v", err)
	}
}
