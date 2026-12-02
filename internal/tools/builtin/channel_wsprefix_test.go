package builtin

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A workspace's own channel is never addressed by its stored "_ws/"
// spelling, and an "@" name is resolved from the run's own workspace, never
// from the catalog (RFC HL §2): a plane holding every channel, with the name
// declared, is still refused on every op.
func TestChannelTool_ReservedWorkspaceNamesRefusedOnEveryOp(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	for name, want := range map[string]string{
		"_ws/ws_1/done":     "reserved for a workspace's own channels",
		"_ws/ws_1/_runtime": "reserved for a workspace's own channels",
		"@sim/done":         "(" + wsChannelNoWorkspace + ")",
	} {
		pctx := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
			rp.Channel = tools.ChannelPolicyValue{
				AllPublish: true, AllSubscribe: true,
				Channels: map[string]tools.ChannelDef{name: {Name: name, Scope: "tenant"}},
			}
		})
		for _, in := range []string{
			`{"op":"publish","channel":"` + name + `","value":{}}`,
			`{"op":"subscribe","channel":"` + name + `"}`,
			`{"op":"peek","channel":"` + name + `"}`,
			`{"op":"ack","channel":"` + name + `","cursor":"cur_0"}`,
			`{"op":"release","channel":"` + name + `"}`,
			`{"op":"await","channels":["` + name + `"]}`,
			`{"op":"broadcast","channels":["` + name + `"],"value":{}}`,
		} {
			res, _ := tool.Execute(pctx, json.RawMessage(in))
			if !res.IsError {
				t.Errorf("%s: want a refusal, got %s", in, res.Text)
				continue
			}
			// release refuses every "@" name before resolving it.
			if !strings.Contains(res.Text, want) && !strings.Contains(res.Text, "holds nothing") {
				t.Errorf("%s: want %q, got %s", in, want, res.Text)
			}
		}
	}
}
