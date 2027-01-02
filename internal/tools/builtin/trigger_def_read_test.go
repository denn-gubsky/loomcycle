package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func TestIsLiteralCredential_OnlyAWholeReferenceIsNotALiteral(t *testing.T) {
	for v, want := range map[string]bool{
		"":                                false,
		"  ":                              false,
		"$cred:slack":                     false,
		"Bearer $cred:slack":              false,
		"$oauth:gh":                       false,
		"Token ${LOOMCYCLE_X}":            false,
		"dummy":                           true,
		"Bearer dummy":                    true,
		"dummy-$cred:slack":               true,
		"${LOOMCYCLE_X:-dummy}":           true,
		"$cred:slack dummy":               true,
		"${run.credentials.default}dummy": true,
	} {
		if got := isLiteralCredential(v); got != want {
			t.Errorf("isLiteralCredential(%q) = %v, want %v", v, got, want)
		}
	}
}

// A stored body that cannot be read as far as its credentials is not answered
// at all, and one whose credentials are fine comes back byte for byte.
func TestEachLiteralCredential_AnUnreadableBodyIsNotPassedOn(t *testing.T) {
	mask := func(c map[string]string, k string) { c[k] = "m" }
	for _, body := range []string{`{"user_credentials":["dummy"]}`, `{"user_credentials":{"a":{"b":"dummy"}}}`, `"dummy"`, `{`} {
		if out, _, ok := eachLiteralCredential(json.RawMessage(body), mask); ok {
			t.Errorf("%s was passed on as %s", body, out)
		}
	}
	same := `{"z":1, "user_credentials":{"b":"$cred:b","a":"$cred:a"}}`
	if out, keys, ok := eachLiteralCredential(json.RawMessage(same), mask); !ok || len(keys) != 0 || string(out) != same {
		t.Errorf("%s came back as %s (%v)", same, out, keys)
	}
	// The decoder that fires the definition takes the key in any case.
	if out, _, ok := eachLiteralCredential(json.RawMessage(`{"User_Credentials":{"a":"dummy"}}`), mask); !ok || strings.Contains(string(out), "dummy") {
		t.Errorf("another spelling of the key kept its literal: %s", out)
	}
}

// triggerReadFamilies are the two families whose definition can hold a
// literal credential.
func triggerReadFamilies(t *testing.T) []struct {
	name, overlay, own string
	base               context.Context
	exec               func(context.Context, string) (map[string]any, string, bool)
	stored             func(string) string
} {
	hook, hookCtx, hookDone := webhookDefFixture(t)
	t.Cleanup(hookDone)
	sched, schedCtx, schedDone := scheduleDefFixture(t)
	t.Cleanup(schedDone)
	run := execOn(t)
	return []struct {
		name, overlay, own string
		base               context.Context
		exec               func(context.Context, string) (map[string]any, string, bool)
		stored             func(string) string
	}{
		{"webhook", `{"enabled":true,"agent":"a","auth":{"signing_secret_env":"LOOMCYCLE_WH_SECRET"},"user_credentials":{"k":"dummy-1"}}`, `{"rate_limit":{"burst":3}}`, hookCtx, run(hook),
			func(id string) string {
				r, err := hook.Store.WebhookDefGet(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				return canonJSON(t, r.Definition)
			}},
		{"schedule", `{"enabled":true,"agent":"job-search-batch","schedule":"0 6 * * *","user_credentials":{"k":"dummy-1"}}`, `{"timezone":"UTC"}`, schedCtx, run(sched),
			func(id string) string {
				r, err := sched.Store.ScheduleDefGet(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				return canonJSON(t, r.Definition)
			}},
	}
}

// TestTriggerDef_AForkCarriesALiteralOnlyForWhoWroteIt: holding a name, or
// taking one nobody holds, does not hand the taker the credential a colleague
// put in a version of it. What is not carried over stops the new version until
// it is supplied. An operator accepts a proposal with what is in it.
func TestTriggerDef_AForkCarriesALiteralOnlyForWhoWroteIt(t *testing.T) {
	member := []string{auth.ScopeRunsCreate}
	for _, f := range triggerReadFamilies(t) {
		t.Run(f.name, func(t *testing.T) {
			dev := signIn(f.base, tools.TierMember, "dev", member)
			carol := signIn(f.base, tools.TierMember, "carol", member)
			ops := signIn(f.base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant})
			must := func(who string, ctx context.Context, in string) (map[string]any, string) {
				t.Helper()
				out, text, no := f.exec(ctx, in)
				if no {
					t.Fatalf("%s: %s", who, text)
				}
				id, _ := out["def_id"].(string)
				return out, id
			}
			check := func(who, id string, carried bool) {
				t.Helper()
				body := f.stored(id)
				if strings.Contains(body, "dummy-1") != carried || strings.Contains(body, `"stripped_credentials":["k"]`) == carried {
					t.Errorf("%s: carried over should be %v: %s", who, carried, body)
				}
			}
			n := 0
			// proposal is dev's version, with dev's literal, of a name nobody holds.
			proposal := func() (string, string) {
				n++
				name := fmt.Sprintf("n%d", n)
				_, id := must("dev's proposal", dev, `{"op":"create","name":"`+name+`","promote":false,"overlay":`+f.overlay+`}`)
				return name, id
			}
			fork := func(name, parent, overlay string) string {
				return `{"op":"fork","name":"` + name + `","parent_def_id":"` + parent + `","overlay":` + overlay + `}`
			}

			// A member's schedule runs as itself, so carol's fork of dev's says so.
			carols := func(overlay string) string {
				if f.name != "schedule" {
					return overlay
				}
				return strings.Replace(overlay, "{", `{"user_id":"carol",`, 1)
			}

			name, id := proposal()
			out, got := must("carol's fork", carol, fork(name, id, carols(f.own)))
			check("a colleague who takes the name", got, false)
			if missing, _ := out["disabled_until_credentials_supplied"].([]any); len(missing) != 1 || missing[0] != "k" {
				t.Errorf("the answer does not name the missing key: %v", out)
			}
			_, got = must("carol supplies the key", carol, fork(name, id, carols(`{"enabled":true,"user_credentials":{"k":"dummy-2"}}`)))
			if body := f.stored(got); strings.Contains(body, "capture_disabled") || !strings.Contains(body, "dummy-2") {
				t.Errorf("a supplied key: %s", body)
			}

			name, id = proposal()
			_, got = must("the author's fork", dev, fork(name, id, f.own))
			check("the author", got, true)
			_, got = must("the author's run's fork", tools.WithRunID(signIn(f.base, tools.TierRun, "dev", member), "r1"), `{"op":"fork","name":"`+name+`","promote":false,"overlay":`+f.own+`}`)
			check("the author's own run", got, true)
			_, got = must("a colleague's run's fork", tools.WithRunID(signIn(f.base, tools.TierRun, "carol", member), "r2"), `{"op":"fork","name":"`+name+`","promote":false,"overlay":`+carols(f.own)+`}`)
			check("a colleague's run", got, false)

			name, id = proposal()
			_, got = must("the operator's fork", ops, fork(name, id, f.own))
			check("an operator", got, true)

			if f.name == "schedule" {
				// The one version of somebody else's a member may edit the hooks
				// of: an operator's proposal of a schedule that runs as it.
				_, id = must("the operator's proposal for carol", ops, `{"op":"create","name":"for-carol","promote":false,"overlay":`+carols(f.overlay)+`}`)
				hook := `{"op":"add_hook","def_id":"` + id + `","hook":{"kind":"memory.set","scope":"user","key":"x"}}`
				_, got = must("carol's hook edit", carol, hook)
				check("a colleague's hook edit", got, false)
				_, mine := must("dev's own", dev, `{"op":"create","name":"mine","overlay":`+f.overlay+`}`)
				_, got = must("dev's hook edit", dev, strings.ReplaceAll(hook, id, mine))
				check("the author's hook edit", got, true)
			}
		})
	}
}

// TestTriggerDef_AProposalIsNoWayToReadTheOriginal: a version a member wrote
// from one it may not read stays hidden from that member, however many forks
// lie between, while one written from nothing is its own to read.
func TestTriggerDef_AProposalIsNoWayToReadTheOriginal(t *testing.T) {
	member := []string{auth.ScopeRunsCreate}
	for _, f := range triggerReadFamilies(t) {
		t.Run(f.name, func(t *testing.T) {
			dev := signIn(f.base, tools.TierMember, "dev", member)
			ops := signIn(f.base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant})
			read := func(ctx context.Context, id string) bool {
				t.Helper()
				out, text, no := f.exec(ctx, `{"op":"get","def_id":"`+id+`"}`)
				if no {
					t.Fatal(text)
				}
				_, whole := out["definition"]
				return whole
			}
			made, text, no := f.exec(ops, `{"op":"create","name":"theirs","overlay":`+f.overlay+`}`)
			if no {
				t.Fatal(text)
			}
			id := made["def_id"].(string)
			for range 2 {
				out, text, no := f.exec(dev, `{"op":"fork","name":"theirs","parent_def_id":"`+id+`","promote":false,"overlay":`+f.own+`}`)
				if no {
					t.Fatal(text)
				}
				id = out["def_id"].(string)
				if _, whole := out["definition"]; whole || read(dev, id) {
					t.Error("a member reads the operator's definition through its own fork")
				}
			}
			own, text, no := f.exec(dev, `{"op":"create","name":"theirs","promote":false,"overlay":`+f.overlay+`}`)
			if no {
				t.Fatal(text)
			}
			if !read(dev, own["def_id"].(string)) {
				t.Error("a member cannot read the version it wrote from nothing")
			}
			// Inside a run: the member's is held to the same rule, the
			// operator's and one with nobody behind it are not.
			for who, c := range map[string]struct {
				ctx  context.Context
				want bool
			}{
				"a member's run":    {signIn(f.base, tools.TierRun, "dev", member), false},
				"an operator's run": {signIn(f.base, tools.TierRun, "ops", []string{auth.ScopeTenant}), true},
			} {
				if got := read(tools.WithRunID(c.ctx, "r1"), id); got != c.want {
					t.Errorf("%s reads the body: %v", who, got)
				}
			}
		})
	}
}

// TestWebhookDef_ATenantOperatorDoesNotTakeTheDeploymentsLiteral: a literal in
// the yaml is the deployment operator's; a fork of the entry in a tenant lands
// without it.
func TestWebhookDef_ATenantOperatorDoesNotTakeTheDeploymentsLiteral(t *testing.T) {
	tool, base, done := webhookDefFixture(t)
	t.Cleanup(done)
	w := tool.Cfg.Webhooks["gh-push"]
	w.UserCredentials = map[string]string{"k": "dummy-1"}
	tool.Cfg.Webhooks["gh-push"] = w
	_, def := webhookForkResult(t, tool, signIn(base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant}), `{"op":"fork","name":"gh-push"}`)
	if len(def.UserCredentials) != 0 || def.Enabled || def.CaptureDisabled == nil {
		t.Errorf("the tenant's fork: %+v", def)
	}
	if _, def = webhookForkResult(t, tool, signIn(base, tools.TierOperatorPlane, "root", []string{auth.ScopeAdmin}), `{"op":"fork","name":"gh-push","parent_def_id":"`+bootstrapped(t, tool)+`"}`); def.UserCredentials["k"] != "dummy-1" {
		t.Errorf("an admin's fork: %+v", def)
	}
}

func bootstrapped(t *testing.T, tool *WebhookDef) string {
	t.Helper()
	rows, err := tool.Store.WebhookDefListByName(context.Background(), "gh-push")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.BootstrappedFromStatic {
			return r.DefID
		}
	}
	t.Fatal("no bootstrapped version")
	return ""
}
