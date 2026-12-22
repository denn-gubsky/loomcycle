package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/effects"
)

type sentEffects struct{ plays []effects.Play }

func (s *sentEffects) Send(_ context.Context, _ fluid.Tree, p effects.Play) int {
	s.plays = append(s.plays, p)
	return 2
}

// op=effect hands its list to the open pages, and stores nothing.
func TestSurface_EffectPlaysOnTheOpenPages(t *testing.T) {
	f := newFluidFixture(t)
	hub := &sentEffects{}
	f.surface.Effects = hub
	ctx := f.runCtx(t, "alice", "", wsSurface)
	f.mustOK(t, ctx, `{"op":"open","name":"game"}`)
	out := f.surfaceOK(t, ctx, `{"op":"open","workspace":"game","tree":{"id":"s","type":"screen","children":[{"id":"score","type":"text","text":"1"}]}}`)
	id, _ := out["exposure_id"].(string)
	before, _ := json.Marshal(f.surfaceOK(t, ctx, `{"op":"get","workspace":"game"}`))

	out = f.surfaceOK(t, ctx, `{"op":"effect","workspace":"game","to":["user:bob","owner"],"effects":[{"motion":"score","attention":"glow","delay_ms":40}]}`)
	if out["delivered"] != float64(2) || out["workspace"] != "game" {
		t.Errorf("answered %v", out)
	}
	b, _ := json.Marshal(hub.plays)
	if want := `[{"exposure":"` + id + `","effects":[{"motion":"score","attention":"glow","delay_ms":40}],"to":["user:bob","owner"]}]`; string(b) != want {
		t.Errorf("sent %s, want %s", b, want)
	}
	for args, code := range map[string]string{
		``:              "invalid_argument",
		`,"effects":[]`: "invalid_argument",
		`,"effects":[{"motion":"score","attention":"spin"}]`:              "invalid_argument",
		`,"effects":[{"motion":"gone","attention":"glow"}]`:               "effect_target_missing",
		`,"to":["bob"],"effects":[{"motion":"score","attention":"glow"}]`: "invalid_argument",
		`,"ops":[],"effects":[{"motion":"score","attention":"glow"}]`:     "",
	} {
		res := f.surfaceCall(t, ctx, `{"op":"effect","workspace":"game"`+args+`}`)
		if !res.IsError || !strings.Contains(res.Text, code) {
			t.Errorf("%s: %s, want %s", args, res.Text, code)
		}
	}
	if len(hub.plays) != 1 {
		t.Errorf("a refused call sent effects: %d", len(hub.plays))
	}
	if after, _ := json.Marshal(f.surfaceOK(t, ctx, `{"op":"get","workspace":"game"}`)); string(after) != string(before) {
		t.Errorf("the surface changed:\n%s\n%s", before, after)
	}
	limited := false
	for range 3 * surfacePostsPerSecond {
		res := f.surfaceCall(t, ctx, `{"op":"effect","workspace":"game","effects":[{"motion":"score","attention":"glow"}]}`)
		limited = limited || res.IsError && strings.Contains(res.Text, "rate_limited")
	}
	if !limited {
		t.Log("the calls were slower than the rate; the bucket was not reached")
	}
}
