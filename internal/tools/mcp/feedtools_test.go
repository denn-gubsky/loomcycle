package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HR P4: the MCP side of an mcp feed — the tool found as a run finds
// it, the destructive hint read off the wire, and only JSON brought back.

// scriptCaller answers tools/list with list as sent on the wire and
// tools/call with result, or err.
type scriptCaller struct {
	list   string
	result string
	err    error
	args   []string
}

func (c *scriptCaller) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	switch method {
	case "initialize":
		return json.RawMessage(`{"protocolVersion":"` + ProtocolVersion + `","serverInfo":{"name":"s","version":"1"},"capabilities":{}}`), nil
	case "tools/list":
		return json.RawMessage(c.list), nil
	case "tools/call":
		b, _ := json.Marshal(params)
		c.args = append(c.args, string(b))
		if c.err != nil {
			return nil, c.err
		}
		return json.RawMessage(c.result), nil
	}
	return nil, errors.New("unknown method " + method)
}

func (c *scriptCaller) Notify(context.Context, string, any) error { return nil }
func (c *scriptCaller) Healthy() bool                             { return true }

const flightsList = `{"tools":[
 {"name":"status","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true,"destructiveHint":false}},
 {"name":"cancel","inputSchema":{"type":"object"},"annotations":{"destructiveHint":true}},
 {"name":"eta","inputSchema":{"type":"object"}},
 {"name":"hidden","inputSchema":{"type":"object"}}]}`

func feedToolsFor(c *scriptCaller) *FeedTools {
	pool := NewPool(func(_, name string) (Caller, error) {
		if name != "flights" {
			return nil, errors.New("no such server")
		}
		return c, nil
	}, nil, func(ctx context.Context) string { return tools.RunIdentity(ctx).TenantID })
	cfg := &config.Config{MCPServers: map[string]config.MCPServer{"flights": {Tools: []string{"status", "cancel", "eta"}}}}
	return &FeedTools{Pool: pool, Cfg: cfg, Dynamic: NewDynamicRegistry()}
}

func TestFeedTools_DescribeReadsTheDestructiveHint(t *testing.T) {
	ft := feedToolsFor(&scriptCaller{list: flightsList})
	ctx := context.Background()
	for tool, want := range map[string]bool{"status": false, "cancel": true, "eta": false} {
		d, err := ft.Describe(ctx, "flights", tool)
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		if d.DeclaresDestructive() != want {
			t.Fatalf("%s: destructive = %v, want %v", tool, d.DeclaresDestructive(), want)
		}
	}
}

func TestFeedTools_DescribeHoldsToTheTenantsServersAndTheFilter(t *testing.T) {
	ft := feedToolsFor(&scriptCaller{list: flightsList})
	for name, c := range map[string]struct{ server, tool, want string }{
		"unknown server": {"trains", "status", `MCP server "trains" is not available to this run`},
		"filtered out":   {"flights", "hidden", `has no tool "hidden"`},
		"no such tool":   {"flights", "gone", `has no tool "gone"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ft.Describe(context.Background(), c.server, c.tool)
			var fe *FeedError
			if !errors.As(err, &fe) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestFeedTools_CallBringsBackJSONOnly(t *testing.T) {
	for name, c := range map[string]struct {
		result, want, errWant string
	}{
		"structured":      {`{"content":[{"type":"text","text":"ignored"}],"structuredContent":{"gate":"B12"}}`, `{"gate":"B12"}`, ""},
		"text json":       {`{"content":[{"type":"text","text":"{\"gate\":\"C3\"}"}]}`, `{"gate":"C3"}`, ""},
		"text not json":   {`{"content":[{"type":"text","text":"gate B12"}]}`, "", "not JSON"},
		"is error":        {`{"content":[{"type":"text","text":"secret upstream detail"}],"isError":true}`, "", "the tool answered an error"},
		"nothing":         {`{"content":[{"type":"image","data":"x","mimeType":"image/png"}]}`, "", "no structured content and no text"},
		"null structured": {`{"content":[{"type":"text","text":"[1,2]"}],"structuredContent":null}`, `[1,2]`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			ft := feedToolsFor(&scriptCaller{list: flightsList, result: c.result})
			got, err := ft.Call(context.Background(), "flights", "status", json.RawMessage(`{"flight":"LH1490"}`))
			if c.errWant != "" {
				if err == nil || !strings.Contains(err.Error(), c.errWant) || strings.Contains(err.Error(), "secret") {
					t.Fatalf("err = %v, want %q", err, c.errWant)
				}
				return
			}
			if err != nil || string(got) != c.want {
				t.Fatalf("got %s, %v; want %s", got, err, c.want)
			}
		})
	}
}

func TestFeedTools_CallRefusesADestructiveToolAndSendsTheArgs(t *testing.T) {
	sc := &scriptCaller{list: flightsList, result: `{"structuredContent":{"ok":true},"content":[]}`}
	ft := feedToolsFor(sc)
	if _, err := ft.Call(context.Background(), "flights", "cancel", nil); err == nil || !strings.Contains(err.Error(), "destructive") {
		t.Fatalf("err = %v", err)
	}
	if len(sc.args) != 0 {
		t.Fatalf("a destructive tool was called: %v", sc.args)
	}
	if _, err := ft.Call(context.Background(), "flights", "eta", nil); err != nil {
		t.Fatal(err)
	}
	if want := `{"name":"eta","arguments":{}}`; len(sc.args) != 1 || sc.args[0] != want {
		t.Fatalf("args = %v, want %s", sc.args, want)
	}
}

func TestFeedTools_CallErrorsHoldNoArguments(t *testing.T) {
	sc := &scriptCaller{list: flightsList, err: fmt.Errorf("post https://flights.test/mcp?key=sk-secret: connection refused")}
	ft := feedToolsFor(sc)
	_, err := ft.Call(context.Background(), "flights", "status", json.RawMessage(`{"flight":"LH1490"}`))
	if err == nil || strings.Contains(err.Error(), "sk-secret") || strings.Contains(err.Error(), "LH1490") {
		t.Fatalf("err = %v", err)
	}
	sc.err = fmt.Errorf("header \"Authorization\" needs ${run.user_bearer}, which this run does not carry: %w", tools.ErrRunCredentialUnavailable)
	if _, err := ft.Call(context.Background(), "flights", "status", nil); err == nil || !strings.Contains(err.Error(), "never the run's own bearer") {
		t.Fatalf("err = %v", err)
	}
}
