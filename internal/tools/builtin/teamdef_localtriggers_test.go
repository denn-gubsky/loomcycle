package builtin

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// localTriggers are the kinds of trigger a team may have of its own. What is
// particular to one kind is tested in its own file.
var localTriggers = []struct {
	kind string // the key under local
	team string // a team with one of them
	has  string // its name
	// other is a second one, named otherName, a fork may send instead.
	otherName, other string
	fields           []string // what the schema describes of one
	described        []string // what the tool's description says
	armed            string   // the names the arming hook sees as schedules
}{
	{"schedules", scheduledTeam, "minute", "hour", `{"schedule":"@hourly","channel":"./ticks"}`,
		[]string{"schedule", "channel", "payload"}, []string{"schedules of its own"}, "minute"},
	{"webhooks", hookedTeam, "github", "gitlab", `{"channel":"./events","auth":{"kind":"bearer","bearer_token_env":"LOOMCYCLE_GL"}}`,
		[]string{"auth", "channel", "payload_mapping"}, []string{"webhooks of its own", "/v1/_teams/<tenant>/<team>/webhooks/<name>"}, ""},
}

// A team that declares triggers is refused on a server that cannot arm them
// (its walk would wait on a clock that never ticks, or an endpoint that never
// answers), and when run by an admin in another tenant than the team's (its
// own channels are not reachable there).
func TestTeamDefRun_RefusesATeamWhoseTriggersCannotRun(t *testing.T) {
	for _, tr := range localTriggers {
		t.Run(tr.kind, func(t *testing.T) {
			tool, base, done := teamDefFixture(t)
			defer done()
			owner := webhookAuthor(tools.WithRunIdentity(base, tools.RunIdentityValue{AgentID: "a_test", TenantID: "acme"}))
			created := createTeam(t, tool, owner, "triggered", tr.team)
			tool.Spawn = textSpawn(func(context.Context, string, teamrun.Prompt, string) (string, error) { return "ok", nil })
			const run = `{"op":"run","name":"triggered","input":"x"}`

			wantRefused(t, execDef(t, tool, owner, run), "no arming wired", "declares "+tr.kind+" of its own", "cannot run them")

			log := &lifecycleLog{}
			log.wire(tool, nil)
			admin := auth.WithPrincipal(tools.WithRunIdentity(base, tools.RunIdentityValue{AgentID: "a_root", TenantID: "globex"}),
				auth.Principal{TenantID: "globex", Subject: "root", Scopes: []string{auth.ScopeAdmin}})
			wantRefused(t, execDef(t, tool, admin, `{"op":"run","def_id":"`+created["def_id"].(string)+`","input":"x"}`), "another tenant",
				"declares "+tr.kind+" of its own and belongs to another tenant", "run it as that tenant")
			if got := log.String(); got != "" {
				t.Errorf("a walk refused for its tenant must cost no run: %s", got)
			}

			// Wired and in its own tenant, the walk arms its triggers and runs.
			if res := execDef(t, tool, owner, run); res.IsError {
				t.Fatalf("run: %s", res.Text)
			}
			if got, want := log.String(), "open,arm:"+tr.armed+",disarm,finish"; got != want {
				t.Errorf("lifecycle = %s, want %s", got, want)
			}
		})
	}
}

// A fork that sends one kind of local trigger replaces that kind and leaves
// the team's channels alone; one that does not send it keeps the parent's.
func TestTeamDefFork_ReplacesOnlyTheLocalTriggersItSends(t *testing.T) {
	for _, tr := range localTriggers {
		t.Run(tr.kind, func(t *testing.T) {
			tool, base, done := teamDefFixture(t)
			defer done()
			ctx := webhookAuthor(base)
			parent := createTeam(t, tool, ctx, "triggered", tr.team)
			channels := atPath(parent, "definition.local.channels")
			for _, tc := range []struct{ overlay, want string }{
				{`{"colors":null}`, tr.has},
				{`{"local":{"` + tr.kind + `":{"` + tr.otherName + `":` + tr.other + `}}}`, tr.otherName},
			} {
				res := teamOp(t, tool, ctx, "fork", "triggered", tc.overlay)
				if res.IsError {
					t.Fatalf("fork %s: %s", tc.overlay, res.Text)
				}
				out := decodeResult(t, res.Text)
				got, _ := atPath(out, "definition.local."+tr.kind).(map[string]any)
				if names := slices.Collect(maps.Keys(got)); !slices.Equal(names, []string{tc.want}) {
					t.Errorf("fork %s: %s = %v, want %s alone", tc.overlay, tr.kind, names, tc.want)
				}
				if got := atPath(out, "definition.local.channels"); channels == nil || !reflect.DeepEqual(got, channels) {
					t.Errorf("fork %s: the team's channels changed: %v, were %v", tc.overlay, got, channels)
				}
			}
		})
	}
}

// The model learns a team's own triggers from the tool's schema and
// description.
func TestTeamDefInputSchema_DescribesLocalTriggers(t *testing.T) {
	var schema map[string]any
	if err := json.Unmarshal((&TeamDef{}).InputSchema(), &schema); err != nil {
		t.Fatalf("the TeamDef input schema does not parse: %v", err)
	}
	for _, tr := range localTriggers {
		one := "properties.overlay.properties.local.properties." + tr.kind + ".additionalProperties.properties."
		for _, field := range tr.fields {
			if atPath(schema, one+field) == nil {
				t.Errorf("local.%s does not describe %q", tr.kind, field)
			}
		}
		for _, text := range tr.described {
			if !strings.Contains((&TeamDef{}).Description(), text) {
				t.Errorf("the TeamDef description does not mention %q", text)
			}
		}
	}
}
