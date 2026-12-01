package builtin

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A workspace's own channel is never addressed by its stored "_ws/"
// spelling, and an "@" name resolves to nothing until the workspace channels
// feature serves it (RFC HL §2): a plane holding every channel, with the name
// declared, is still refused on every op.
func TestChannelTool_ReservedWorkspaceNamesRefusedOnEveryOp(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	for _, name := range []string{"_ws/ws_1/done", "_ws/ws_1/_runtime", "@sim/done"} {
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
			if !res.IsError || !strings.Contains(res.Text, "reserved for a workspace's own channels") {
				t.Errorf("%s: want the workspace reservation, got %s", in, res.Text)
			}
		}
	}
}
