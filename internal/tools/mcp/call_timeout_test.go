package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// slowCaller is a server whose tool answers after wait.
type slowCaller struct {
	scriptCaller
	wait time.Duration
}

func (c *slowCaller) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if method == "tools/call" {
		select {
		case <-time.After(c.wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.scriptCaller.Call(ctx, method, params)
}

func slowPool(wait, limit time.Duration) *Pool {
	c := &slowCaller{scriptCaller: scriptCaller{list: flightsList, result: `{"content":[{"type":"text","text":"done"}]}`}, wait: wait}
	p := NewPool(func(_, _ string) (Caller, error) { return c, nil }, nil, nil)
	p.SetResultPolicy(func(_, _ string) ResultPolicy { return ResultPolicy{CallTimeout: limit} })
	return p
}

// call_timeout_seconds ends one tool call: the model reads a failed call and
// the run goes on. A call inside the limit, and one to a server without a
// limit, answer as before.
func TestMCPTool_CallTimeoutFailsTheCallNotTheRun(t *testing.T) {
	for name, tc := range map[string]struct {
		wait, limit time.Duration
		fails       bool
	}{
		"past the limit":   {time.Minute, 30 * time.Second, true},
		"inside the limit": {20 * time.Minute, 30 * time.Minute, false},
		"no limit":         {20 * time.Minute, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				res, err := NewTool(slowPool(tc.wait, tc.limit), "flights", ToolDescriptor{Name: "status"}).Execute(t.Context(), json.RawMessage(`{}`))
				if err != nil {
					t.Fatalf("the run was ended: %v", err)
				}
				if res.IsError != tc.fails {
					t.Fatalf("IsError = %v: %s", res.IsError, res.Text)
				}
				if tc.fails && (!strings.Contains(res.Text, "call_timeout_seconds") || time.Since(start) != tc.limit) {
					t.Errorf("after %s: %s", time.Since(start), res.Text)
				}
			})
		})
	}
}

// The caller's own cancellation still ends the call as a hard error.
func TestMCPTool_CallTimeoutLeavesTheRunsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err := NewTool(slowPool(time.Hour, time.Minute), "flights", ToolDescriptor{Name: "status"}).Execute(ctx, nil)
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errCallTimeout) {
			t.Errorf("err = %v, want the run's own deadline", err)
		}
	})
}

// A feed and a document sync call within the limit too, and say it passed.
func TestCallTimeout_BoundsFeedsAndDocumentSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		feed, sync := feedToolsFor(nil), syncToolsFor(nil)
		feed.Pool, sync.Pool = slowPool(time.Hour, time.Minute), slowPool(time.Hour, time.Minute)
		if _, err := feed.Call(t.Context(), "flights", "status", nil); err == nil || !strings.Contains(err.Error(), "in time") {
			t.Errorf("feed: %v", err)
		}
		if _, err := sync.Call(t.Context(), "flights", "status", nil, 1<<20); err == nil || !strings.Contains(err.Error(), "in time") {
			t.Errorf("sync: %v", err)
		}
	})
}
