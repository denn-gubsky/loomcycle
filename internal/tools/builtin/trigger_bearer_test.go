package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func putCredential(t *testing.T, e *credential.Engine, tenant, scope, scopeID, name string, allowed *[]string) {
	t.Helper()
	if allowed != nil {
		var err error
		if allowed, err = credential.NormalizeAllowedURLs(allowed); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.PutInline(context.Background(), credential.Identity{TenantID: tenant, Scope: scope, ScopeID: scopeID, Name: name}, "value-"+name, nil, allowed, nil); err != nil {
		t.Fatal(err)
	}
}

func bearerOverlay(extra string) string {
	return `{"enabled":true,"delivery":"spawn","agent":"a","auth":{"signing_secret_env":"LOOMCYCLE_S"}` + extra + `}`
}

// A webhook's user_bearer is a tenant-level credential the author holds, kept
// as the reference; one restricted by allowed_urls too, since it is resolved
// for each server. An agent's or a user's credential of the name does not
// count: the run resolves the bearer at tenant level only.
func TestWebhookDefTool_UserBearerIsACredentialTheAuthorHolds(t *testing.T) {
	tool, ctx, _ := storedSecretFixture(t)
	e := tool.Credentials
	putCredential(t, e, "acme", "tenant", "", "tok", nil)
	putCredential(t, e, "acme", "agent", "a", "agent-tok", nil)
	putCredential(t, e, "acme", "tenant", "", "pinned", &[]string{"https://forge.example.com/mcp"})
	putCredential(t, e, "other", "tenant", "", "foreign", nil)

	for name, ref := range map[string]string{"t": "$cred:tok", "pin": "$cred:pinned"} {
		if text, isErr := webhookCreate(t, tool, ctx, name, bearerOverlay(`,"user_bearer":"`+ref+`"`)); isErr {
			t.Fatalf("%s: %s", ref, text)
		}
		if got := acmeWebhook(t, tool, name).UserBearer; got != ref {
			t.Errorf("%s: stored user_bearer %q", ref, got)
		}
	}
	for _, tc := range []struct{ name, overlay, want string }{
		{"a literal", bearerOverlay(`,"user_bearer":"ghp_literalTokenValue123"`), "takes only a stored credential"},
		{"a missing credential", bearerOverlay(`,"user_bearer":"$cred:gone"`), `names no tenant-level credential in tenant "acme"`},
		{"the agent's", bearerOverlay(`,"user_bearer":"$cred:agent-tok"`), "names no tenant-level credential"},
		{"another tenant's", bearerOverlay(`,"user_bearer":"$cred:foreign"`), "names no tenant-level credential"},
		{"on a channel", `{"enabled":true,"delivery":"channel","channel":"c","auth":{"signing_secret_env":"LOOMCYCLE_S"},"user_bearer":"$cred:tok"}`, "forbids user_bearer"},
		{"on a team", `{"enabled":true,"delivery":"team","team":"t","auth":{"signing_secret_env":"LOOMCYCLE_S"},"user_bearer":"$cred:tok"}`, "forbids credentials"},
	} {
		if text, isErr := webhookCreate(t, tool, ctx, "w", tc.overlay); !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%s: %s, want a refusal mentioning %q", tc.name, text, tc.want)
		}
	}

	noTenant := tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test"})
	noTenant = auth.WithPrincipal(noTenant, auth.Principal{Subject: "dev", Scopes: []string{auth.ScopeTenant}})
	if text, isErr := webhookCreate(t, tool, noTenant, "w", bearerOverlay(`,"user_bearer":"$cred:tok"`)); !isErr || !strings.Contains(text, "may not be set by an author with no tenant") {
		t.Errorf("an author with no tenant: %s", text)
	}
}

// A fork keeps the parent's bearer, a fork naming one replaces it, and the
// replacement is checked like a new one.
func TestWebhookDefTool_AForkKeepsOrReplacesTheBearer(t *testing.T) {
	tool, ctx, _ := storedSecretFixture(t)
	putCredential(t, tool.Credentials, "acme", "tenant", "", "one", nil)
	putCredential(t, tool.Credentials, "acme", "tenant", "", "two", nil)
	if text, isErr := webhookCreate(t, tool, ctx, "w", bearerOverlay(`,"user_bearer":"$cred:one"`)); isErr {
		t.Fatal(text)
	}
	fork := func(overlay string) (string, bool) {
		res, err := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"w","overlay":`+overlay+`}`))
		if err != nil {
			t.Fatal(err)
		}
		return res.Text, res.IsError
	}
	if text, isErr := fork(`{"rate_limit":{"requests_per_minute":10}}`); isErr {
		t.Fatal(text)
	}
	if got := acmeWebhook(t, tool, "w").UserBearer; got != "$cred:one" {
		t.Errorf("a fork without user_bearer: %q, want the parent's", got)
	}
	if text, isErr := fork(`{"user_bearer":"$cred:two"}`); isErr {
		t.Fatal(text)
	}
	if got := acmeWebhook(t, tool, "w").UserBearer; got != "$cred:two" {
		t.Errorf("a fork naming another: %q", got)
	}
	if text, isErr := fork(`{"user_bearer":"$cred:gone"}`); !isErr || !strings.Contains(text, "names no tenant-level credential") {
		t.Errorf("a fork naming a missing credential: %s", text)
	}
	// An explicit "" removes it: a key omitted keeps the parent's, a key
	// present and empty is the author emptying the field.
	if text, isErr := fork(`{"user_bearer":""}`); isErr {
		t.Fatal(text)
	}
	if got := acmeWebhook(t, tool, "w").UserBearer; got != "" {
		t.Errorf("a fork with user_bearer \"\": %q, want it removed", got)
	}
}

// A schedule's fork clears user_bearer the same way, and keeps it when the
// overlay does not name it.
func TestScheduleDefTool_AForkWithAnEmptyBearerRemovesIt(t *testing.T) {
	tool, ctx := scheduleBearerFixture(t)
	putCredential(t, tool.Credentials, "acme", "tenant", "", "tok", nil)
	if text, isErr := scheduleCreate(t, tool, ctx, "s", `{"agent":"digest","schedule":"0 6 * * *","user_id":"alice","user_bearer":"$cred:tok"}`); isErr {
		t.Fatal(text)
	}
	fork := func(overlay string) {
		t.Helper()
		res, err := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"s","overlay":`+overlay+`}`))
		if err != nil || res.IsError {
			t.Fatalf("fork %s: %v %s", overlay, err, res.Text)
		}
	}
	fork(`{"schedule":"0 7 * * *"}`)
	if got := activeScheduleDef(t, tool, "s").UserBearer; got != "$cred:tok" {
		t.Errorf("a fork without user_bearer: %q, want the parent's", got)
	}
	fork(`{"user_bearer":""}`)
	if got := activeScheduleDef(t, tool, "s").UserBearer; got != "" {
		t.Errorf("a fork with user_bearer \"\": %q, want it removed", got)
	}
}

// A fork of a static webhook keeps its user_bearer, and is judged on it like
// any bearer it writes: the author must hold the credential.
func TestWebhookDefTool_AForkOfAStaticDefinitionKeepsItsBearer(t *testing.T) {
	tool, ctx, _ := storedSecretFixture(t)
	static := tool.Cfg.Webhooks["gh-push"]
	static.UserBearer = "$cred:static-tok"
	tool.Cfg.Webhooks["gh-push"] = static
	fork := func() (string, bool) {
		res, err := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"gh-push","overlay":{"rate_limit":{"requests_per_minute":10}}}`))
		if err != nil {
			t.Fatal(err)
		}
		return res.Text, res.IsError
	}
	if text, isErr := fork(); !isErr || !strings.Contains(text, "names no tenant-level credential") {
		t.Fatalf("a fork carrying a bearer its author does not hold: %s", text)
	}
	putCredential(t, tool.Credentials, "acme", "tenant", "", "static-tok", nil)
	if text, isErr := fork(); isErr {
		t.Fatal(text)
	}
	if got := acmeWebhook(t, tool, "gh-push").UserBearer; got != "$cred:static-tok" {
		t.Errorf("the fork's user_bearer %q, want the static definition's", got)
	}
}

// scheduleBearerFixture is the ScheduleDef fixture with a credential engine
// and an author in tenant acme.
func scheduleBearerFixture(t *testing.T) (*ScheduleDef, context.Context) {
	t.Helper()
	tool, base, cleanup := scheduleDefFixture(t)
	t.Cleanup(cleanup)
	sealer, err := credential.NewSealer(base64.StdEncoding.EncodeToString(make([]byte, 32)), "")
	if err != nil {
		t.Fatal(err)
	}
	tool.Credentials = credential.NewEngine(tool.Store, sealer)
	ctx := tools.WithRunIdentity(base, tools.RunIdentityValue{AgentID: "a_test", TenantID: "acme"})
	ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: "acme", Subject: "dev", Scopes: []string{auth.ScopeTenant}})
	return tool, ctx
}

func scheduleCreate(t *testing.T, tool *ScheduleDef, ctx context.Context, name, overlay string) (string, bool) {
	t.Helper()
	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"`+name+`","overlay":`+overlay+`}`))
	if err != nil {
		t.Fatal(err)
	}
	return res.Text, res.IsError
}

func activeScheduleDef(t *testing.T, tool *ScheduleDef, name string) mergedScheduleDef {
	t.Helper()
	row, err := tool.Store.ScheduleDefGetActive(context.Background(), "acme", name)
	if err != nil {
		t.Fatal(err)
	}
	var d mergedScheduleDef
	if err := json.Unmarshal(row.Definition, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// A schedule's user_bearer follows the same rules. Its user_id's personal
// credential does not count: the author need not be that user, and the run
// resolves the bearer at tenant level only.
func TestScheduleDefTool_UserBearerIsACredentialTheAuthorHolds(t *testing.T) {
	tool, ctx := scheduleBearerFixture(t)
	e := tool.Credentials
	putCredential(t, e, "acme", "tenant", "", "tok", nil)
	putCredential(t, e, "acme", "user", "alice", "alice-tok", nil)
	base := `"agent":"digest","schedule":"0 6 * * *","user_id":"alice"`

	for name, ref := range map[string]string{"t": "$cred:tok"} {
		if text, isErr := scheduleCreate(t, tool, ctx, name, `{`+base+`,"user_bearer":"`+ref+`"}`); isErr {
			t.Fatalf("%s: %s", ref, text)
		}
		if got := activeScheduleDef(t, tool, name).UserBearer; got != ref {
			t.Errorf("%s: stored %q", ref, got)
		}
	}
	for _, tc := range []struct{ name, overlay, want string }{
		{"a literal", `{` + base + `,"user_bearer":"Bearer abc"}`, "takes only a stored credential"},
		{"a missing credential", `{` + base + `,"user_bearer":"$cred:gone"}`, "names no tenant-level credential"},
		{"its user_id's own", `{` + base + `,"user_bearer":"$cred:alice-tok"}`, "names no tenant-level credential"},
		{"on a channel", `{"delivery":"channel","channel":"c","schedule":"0 6 * * *","user_bearer":"$cred:tok"}`, "forbids credentials"},
		{"on a team", `{"delivery":"team","team":"t","schedule":"0 6 * * *","user_bearer":"$cred:tok"}`, "forbids credentials"},
	} {
		if text, isErr := scheduleCreate(t, tool, ctx, "s", tc.overlay); !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%s: %s, want a refusal mentioning %q", tc.name, text, tc.want)
		}
	}
}

// A fork keeps require_known_user, and an explicit false turns it off; a
// webhook that maps no user cannot ask for one.
func TestWebhookDefTool_AForkKeepsOrTurnsOffRequireKnownUser(t *testing.T) {
	tool, ctx, _ := storedSecretFixture(t)
	if text, isErr := webhookCreate(t, tool, ctx, "unmapped", bearerOverlay(`,"require_known_user":true`)); !isErr || !strings.Contains(text, "payload_mapping.user_id") {
		t.Errorf("without a mapped user: %s", text)
	}
	if text, isErr := webhookCreate(t, tool, ctx, "w", bearerOverlay(`,"require_known_user":true,"payload_mapping":{"user_id":"$.user"}`)); isErr {
		t.Fatal(text)
	}
	for _, step := range []struct {
		overlay string
		want    bool
	}{{`{"rate_limit":{"requests_per_minute":10}}`, true}, {`{"require_known_user":false}`, false}} {
		res, err := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"w","overlay":`+step.overlay+`}`))
		if err != nil || res.IsError {
			t.Fatalf("fork %s: %v %s", step.overlay, err, res.Text)
		}
		if got := acmeWebhook(t, tool, "w").RequireKnownUser; got != step.want {
			t.Errorf("after fork %s: %v, want %v", step.overlay, got, step.want)
		}
	}
}

// Only an admin outside a run writes act_as_user. A tenant operator is refused
// when it asks for it; its fork of an admin's webhook loses it, says so, and
// still checks the user.
func TestWebhookDefTool_OnlyAnAdminOutsideARunWritesActAsUser(t *testing.T) {
	tool, operator, _ := storedSecretFixture(t)
	admin := auth.WithPrincipal(operator, auth.Principal{TenantID: "acme", Subject: "root", Scopes: []string{auth.ScopeAdmin}})
	const act = `,"act_as_user":true,"act_as_users":["alice"],"payload_mapping":{"user_id":"$.user"}`
	for name, ctx := range map[string]context.Context{"a tenant operator": operator, "an admin's run": tools.WithRunID(admin, "run_1")} {
		if text, isErr := webhookCreate(t, tool, ctx, "refused", bearerOverlay(act)); !isErr || !strings.Contains(text, "admin") {
			t.Errorf("%s wrote act_as_user: %s", name, text)
		}
	}
	if text, isErr := webhookCreate(t, tool, admin, "w", bearerOverlay(act)); isErr {
		t.Fatal(text)
	}
	fork := func(ctx context.Context, overlay string) string {
		t.Helper()
		res, err := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"w","overlay":`+overlay+`}`))
		if err != nil || res.IsError {
			t.Fatalf("fork %s: %v %s", overlay, err, res.Text)
		}
		return res.Text
	}
	const other = `{"rate_limit":{"requests_per_minute":10}}`
	if text := fork(admin, other); strings.Contains(text, "act_as_user_dropped") {
		t.Errorf("an admin's fork dropped it: %s", text)
	}
	if w := acmeWebhook(t, tool, "w"); !w.ActAsUser || !slices.Equal(w.ActAsUsers, []string{"alice"}) || w.DefID == "" || w.ACLOwner == nil || w.ACLOwner.Subject != "root" {
		t.Errorf("an admin's fork: %+v", w)
	}
	if text := fork(operator, other); !strings.Contains(text, "act_as_user_dropped") {
		t.Errorf("the answer does not say act_as_user was dropped: %s", text)
	}
	if w := acmeWebhook(t, tool, "w"); w.ActAsUser || w.ActAsUsers != nil || !w.RequireKnownUser {
		t.Errorf("a tenant operator's fork: %+v", w)
	}
	fork(admin, `{"act_as_user":true,"act_as_users":["alice"]}`)
	fork(admin, `{"act_as_user":false}`)
	if w := acmeWebhook(t, tool, "w"); w.ActAsUser || w.ActAsUsers != nil {
		t.Errorf("an admin turned it off: %+v", w)
	}
}

// Bringing back a retired act_as_user version is an admin's, as writing one
// is; anyone who may retire it may still switch it off, and a version without
// act_as_user comes back as before.
func TestWebhookDefTool_OnlyAnAdminBringsBackARetiredActAsUser(t *testing.T) {
	tool, operator, _ := storedSecretFixture(t)
	admin := auth.WithPrincipal(operator, auth.Principal{TenantID: "acme", Subject: "root", Scopes: []string{auth.ScopeAdmin}})
	const mapped = `,"payload_mapping":{"user_id":"$.user"}`
	id := func(name, overlay string) string {
		t.Helper()
		if text, isErr := webhookCreate(t, tool, admin, name, overlay); isErr {
			t.Fatal(text)
		}
		return acmeWebhook(t, tool, name).DefID
	}
	retire := func(ctx context.Context, defID string, retired bool) string {
		t.Helper()
		res, err := tool.Execute(ctx, json.RawMessage(fmt.Sprintf(`{"op":"retire","def_id":%q,"retired":%v}`, defID, retired)))
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			return res.Text
		}
		return ""
	}
	act, plain := id("act", bearerOverlay(mapped+`,"act_as_user":true`)), id("plain", bearerOverlay(mapped))
	for _, d := range []string{act, plain} {
		if text := retire(operator, d, true); text != "" {
			t.Fatalf("a tenant operator could not switch it off: %s", text)
		}
	}
	if text := retire(operator, act, false); !strings.Contains(text, "act_as_user") {
		t.Errorf("a tenant operator brought back act_as_user: %q", text)
	}
	if text := retire(operator, plain, false); text != "" {
		t.Errorf("a plain version: %s", text)
	}
	if text := retire(admin, act, false); text != "" {
		t.Errorf("an admin: %s", text)
	}
}
