package teamruntest

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A trigger is a stored start of runs: a schedule fires on its slot and an
// inbound webhook on each delivery, neither with the author's token in hand.
// So what may write one, switch one back on or fire one is held to the scope
// POST /v1/runs asks for.

// trigger is one trigger family, with an overlay any member may store.
type trigger struct {
	tool    string // the MCP name, and /v1/_<tool>
	overlay string
	hooks   bool // the family has add_hook and remove_hook
}

var triggers = []trigger{
	{"scheduledef", `{"agent":"worker","schedule":"0 6 * * *"}`, true},
	{"webhookdef", `{"enabled":true,"delivery":"spawn","agent":"worker","auth":{"signing_secret_env":"LOOMCYCLE_WH_SECRET"}}`, false},
}

const memoryHook = `{"kind":"memory.set","scope":"user","key":"k"}`

// versions is how many versions of name the family holds, in any tenant.
func (e *env) versions(tr trigger, name string) int {
	e.t.Helper()
	if tr.tool == "webhookdef" {
		rows, err := e.st.WebhookDefListByName(context.Background(), name)
		if err != nil {
			e.t.Fatal(err)
		}
		return len(rows)
	}
	rows, err := e.st.ScheduleDefListByName(context.Background(), name)
	if err != nil {
		e.t.Fatal(err)
	}
	return len(rows)
}

func TestTrigger_AMemberWithoutRunsCreateCannotWriteOrReenableOne(t *testing.T) {
	for _, tr := range triggers {
		for _, s := range surfaces {
			for name, scopes := range map[string][]string{
				"runs:read":    {auth.ScopeRunsRead},
				"channel:read": {auth.ScopeChannelRead},
				"no scopes":    nil,
			} {
				t.Run(tr.tool+"/"+s.name+"/"+name, func(t *testing.T) {
					e := newEnv(t, false)
					bob := e.mint("bob", scopes...)
					calls := []struct{ op, input string }{
						{"create", `{"op":"create","name":"mine","overlay":` + tr.overlay + `}`},
						{"create", `{"op":"create","name":"mine","promote":false,"overlay":` + tr.overlay + `}`},
						{"fork", `{"op":"fork","name":"mine","overlay":` + tr.overlay + `}`},
						{"retire", `{"op":"retire","def_id":"def_none","retired":false}`},
						// Read as the tool reads its input: any key case, the
						// last of a repeated key.
						{"create", `{"OP":"create","name":"mine","overlay":` + tr.overlay + `}`},
						{"create", `{"op":"list","name":"mine","op":"create","overlay":` + tr.overlay + `}`},
						{"retire", `{"op":"retire","def_id":"def_none","retired":true,"retired":false}`},
					}
					if tr.hooks {
						calls = append(calls,
							struct{ op, input string }{"add_hook", `{"op":"add_hook","def_id":"def_none","hook":` + memoryHook + `}`},
							struct{ op, input string }{"remove_hook", `{"op":"remove_hook","def_id":"def_none","hook_index":0}`})
					}
					for _, c := range calls {
						o := s.callDef(e, tr.tool, bob, c.input)
						if !o.forbidden || o.atRoute || !strings.Contains(o.text, "op="+c.op) || !strings.Contains(o.text, auth.ScopeRunsCreate) {
							t.Errorf("%s: forbidden=%v atRoute=%v %q; want the per-op refusal naming runs:create", c.input, o.forbidden, o.atRoute, o.text)
						}
					}
					if n := e.versions(tr, "mine"); n != 0 {
						t.Errorf("%d versions stored after the refusals, want none", n)
					}
				})
			}
		}
	}
}

// A login declared under principals: is held like a minted token.
func TestTrigger_ADeclaredPrincipalWithoutRunsCreateIsRefused(t *testing.T) {
	e := newEnv(t, false)
	id := e.seedSchedule("monitor")
	for _, tr := range triggers {
		for _, s := range surfaces {
			o := s.callDef(e, tr.tool, declaredToken, `{"op":"create","name":"mine","overlay":`+tr.overlay+`}`)
			if !o.forbidden || o.atRoute || !strings.Contains(o.text, "op=create") || !strings.Contains(o.text, auth.ScopeRunsCreate) {
				t.Errorf("%s over %s: forbidden=%v atRoute=%v %q; want the per-op refusal", tr.tool, s.name, o.forbidden, o.atRoute, o.text)
			}
		}
		if n := e.versions(tr, "mine"); n != 0 {
			t.Errorf("%s: %d versions stored, want none", tr.tool, n)
		}
	}
	for _, verb := range []string{"run-now", "resume"} {
		if resp, raw := e.do("/v1/_schedules/"+id+"/"+verb, declaredToken, "", nil); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s = %d %s, want 403", verb, resp.StatusCode, raw)
		}
	}
	// The login itself works: the refusals above are the scope's.
	if resp, raw := e.do("/v1/_schedules/"+id+"/pause", declaredToken, "", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("pause = %d %s, want 200", resp.StatusCode, raw)
	}
}

// Reading a trigger and switching one off start nothing, so they stay open.
func TestTrigger_AReadOnlyMemberKeepsReadingAndRetiring(t *testing.T) {
	for _, tr := range triggers {
		for _, s := range surfaces {
			t.Run(tr.tool+"/"+s.name, func(t *testing.T) {
				e := newEnv(t, false)
				bob := e.mint("bob", auth.ScopeRunsRead)
				for _, input := range []string{
					`{"op":"list","name":"mine"}`,
					`{"op":"get","def_id":"def_none"}`,
					`{"op":"retire","def_id":"def_none","retired":true}`,
				} {
					if o := s.callDef(e, tr.tool, bob, input); o.forbidden {
						t.Errorf("%s was refused: %q; want the tool's own answer", input, o.text)
					}
				}
			})
		}
	}
}

func TestTrigger_AMemberWithRunsCreateWritesOne(t *testing.T) {
	for _, tr := range triggers {
		for _, s := range surfaces {
			t.Run(tr.tool+"/"+s.name, func(t *testing.T) {
				e := newEnv(t, false)
				bob := e.mint("bob", auth.ScopeRunsCreate)
				ok := func(input string) string {
					t.Helper()
					o := s.callDef(e, tr.tool, bob, input)
					if o.forbidden || o.toolError {
						t.Fatalf("%s: forbidden=%v toolError=%v %q", input, o.forbidden, o.toolError, o.text)
					}
					var row struct {
						DefID string `json:"def_id"`
					}
					if err := json.Unmarshal([]byte(o.text), &row); err != nil || row.DefID == "" {
						t.Fatalf("%s answered %q", input, o.text)
					}
					return row.DefID
				}
				ok(`{"op":"create","name":"mine","overlay":` + tr.overlay + `}`)
				id := ok(`{"op":"fork","name":"mine","overlay":` + tr.overlay + `}`)
				if tr.hooks {
					id = ok(`{"op":"add_hook","def_id":"` + id + `","hook":` + memoryHook + `}`)
					id = ok(`{"op":"remove_hook","def_id":"` + id + `","hook_index":0}`)
				}
				ok(`{"op":"retire","def_id":"` + id + `","retired":true}`)
				ok(`{"op":"retire","def_id":"` + id + `","retired":false}`)
			})
		}
	}
}

// operators are the callers the check must not touch.
var operators = map[string]struct {
	open   bool
	bearer func(e *env) string
}{
	"substrate:tenant": {bearer: func(e *env) string { return e.mint("op", auth.ScopeTenant) }},
	"substrate:admin":  {bearer: func(e *env) string { return e.mint("root", auth.ScopeAdmin) }},
	"the legacy token": {bearer: func(*env) string { return legacyToken }},
	"open mode":        {open: true, bearer: func(*env) string { return "" }},
}

func TestTrigger_OperatorsAreUnchanged(t *testing.T) {
	for who, caller := range operators {
		for _, tr := range triggers {
			for _, s := range surfaces {
				t.Run(who+"/"+tr.tool+"/"+s.name, func(t *testing.T) {
					e := newEnv(t, caller.open)
					bearer := caller.bearer(e)
					for _, op := range []string{"create", "fork"} {
						if o := s.callDef(e, tr.tool, bearer, `{"op":"`+op+`","name":"ops","overlay":`+tr.overlay+`}`); o.forbidden || o.toolError {
							t.Errorf("%s: forbidden=%v toolError=%v %q", op, o.forbidden, o.toolError, o.text)
						}
					}
				})
			}
		}
	}
}

// seedSchedule stores a paused schedule of tenant acme whose runs are user's,
// due in an hour.
func (e *env) seedSchedule(user string) string {
	e.t.Helper()
	ctx := context.Background()
	row, err := e.st.ScheduleDefCreate(ctx, store.ScheduleDefRow{
		DefID: "def_nightly", Name: "nightly", Version: 1, TenantID: tenant,
		Definition: json.RawMessage(`{"agent":"worker","schedule":"0 6 * * *","tenant_id":"` + tenant + `","user_id":"` + user + `"}`),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.st.ScheduleRunStateSeed(ctx, row.DefID, time.Now().Add(time.Hour)); err != nil {
		e.t.Fatal(err)
	}
	if err := e.st.ScheduleRunStatePause(ctx, row.DefID, time.Now().Add(24*time.Hour)); err != nil {
		e.t.Fatal(err)
	}
	return row.DefID
}

func (e *env) scheduleState(defID string) store.ScheduleRunStateRow {
	e.t.Helper()
	row, err := e.st.ScheduleRunStateGet(context.Background(), defID)
	if err != nil {
		e.t.Fatal(err)
	}
	return row
}

// run-now and resume are HTTP only. On its own schedule a member without
// runs:create is refused both, and nothing about the schedule moves; pausing
// it stays open.
func TestTrigger_RunNowAndResumeNeedRunsCreate(t *testing.T) {
	e := newEnv(t, false)
	id := e.seedSchedule("bob")
	bob := e.mint("bob", auth.ScopeRunsRead)
	for _, verb := range []string{"run-now", "resume"} {
		resp, raw := e.do("/v1/_schedules/"+id+"/"+verb, bob, "", nil)
		var body struct {
			Code          string `json:"code"`
			RequiredScope string `json:"required_scope"`
		}
		_ = json.Unmarshal(raw, &body)
		if resp.StatusCode != http.StatusForbidden || body.Code != "insufficient_scope" || body.RequiredScope != auth.ScopeRunsCreate {
			t.Errorf("%s = %d %s; want 403 insufficient_scope naming runs:create", verb, resp.StatusCode, raw)
		}
	}
	st := e.scheduleState(id)
	if !st.NextRunAt.After(time.Now()) {
		t.Errorf("next_run_at = %v after a refused run-now, want it left in the future", st.NextRunAt)
	}
	if st.PausedUntil.IsZero() {
		t.Error("a refused resume cleared the pause")
	}
	if resp, raw := e.do("/v1/_schedules/"+id+"/pause", bob, "", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("pause = %d %s, want 200", resp.StatusCode, raw)
	}
}

func TestTrigger_RunNowAndResumeServeWhoMayStartRuns(t *testing.T) {
	callers := map[string]struct {
		open   bool
		bearer func(e *env) string
	}{
		"runs:create": {bearer: func(e *env) string { return e.mint("bob", auth.ScopeRunsCreate) }},
	}
	for who, c := range operators {
		callers[who] = c
	}
	for who, caller := range callers {
		t.Run(who, func(t *testing.T) {
			e := newEnv(t, caller.open)
			id := e.seedSchedule("bob")
			bearer := caller.bearer(e)
			for _, verb := range []string{"resume", "run-now"} {
				if resp, raw := e.do("/v1/_schedules/"+id+"/"+verb, bearer, "", nil); resp.StatusCode != http.StatusOK {
					t.Errorf("%s = %d %s, want 200", verb, resp.StatusCode, raw)
				}
			}
			if st := e.scheduleState(id); !st.PausedUntil.IsZero() || st.NextRunAt.After(time.Now()) {
				t.Errorf("paused_until=%v next_run_at=%v, want resumed and due", st.PausedUntil, st.NextRunAt)
			}
		})
	}
}
