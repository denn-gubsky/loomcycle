package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func outboundFixture(t *testing.T, creds fakeRouteCreds, hosts ...string) *OutboundWebhookDef {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	tool := &OutboundWebhookDef{Store: s, Hosts: hosts}
	if creds != nil {
		// A nil map in the interface would not be a nil interface.
		tool.Credentials = creds
	}
	return tool
}

func runOutbound(t *testing.T, tool *OutboundWebhookDef, ctx context.Context, input string) (map[string]any, string, bool) {
	t.Helper()
	res, err := tool.Execute(ctx, json.RawMessage(input))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.IsError {
		return nil, res.Text, true
	}
	return decodeResult(t, res.Text), res.Text, false
}

func wantOutboundRefused(t *testing.T, tool *OutboundWebhookDef, ctx context.Context, input, want string) {
	t.Helper()
	_, text, isErr := runOutbound(t, tool, ctx, input)
	if !isErr || !strings.Contains(text, want) {
		t.Fatalf("%s\n got (error=%v): %s\nwant an error containing %q", input, isErr, text, want)
	}
}

func mustOutbound(t *testing.T, tool *OutboundWebhookDef, ctx context.Context, input string) map[string]any {
	t.Helper()
	out, text, isErr := runOutbound(t, tool, ctx, input)
	if isErr {
		t.Fatalf("%s\nrefused: %s", input, text)
	}
	return out
}

const crmDef = `{"url":"https://crm.example.com/hooks/alerts/{topic}","auth":{"credential":"$cred:crm-token"},"params":{"topic":{"in":"path"}}}`

var crmCreds = fakeRouteCreds{
	"acme/tenant//crm-token": restrictedTo("https://crm.example.com/hooks"),
}

func TestOutboundWebhookDef_CreateStoresAVersionAndMakesItActive(t *testing.T) {
	tool := outboundFixture(t, crmCreds)
	ctx := routeOperatorCtx("acme")
	out := mustOutbound(t, tool, ctx, `{"op":"create","name":"crm-alerts","definition":`+crmDef+`,"description":"first"}`)
	if out["version"].(float64) != 1 || out["promoted"] != true || out["level"] != "tenant" || out["created_by"] != "op-acme" {
		t.Fatalf("create: %v", out)
	}
	if !strings.HasPrefix(out["def_id"].(string), "owd_") || len(out["content_sha256"].(string)) != 64 {
		t.Fatalf("ids: %v", out)
	}
	row, err := tool.Store.OutboundWebhookDefResolve(ctx, "acme", "", "crm-alerts")
	if err != nil || row.DefID != out["def_id"] {
		t.Fatalf("the created version is not what a run resolves: %v, %v", row.DefID, err)
	}
	// A second create of the name is refused; fork writes version 2.
	wantOutboundRefused(t, tool, ctx, `{"op":"create","name":"crm-alerts","definition":`+crmDef+`}`, "use fork")
	v2 := mustOutbound(t, tool, ctx, `{"op":"fork","name":"crm-alerts"}`)
	if v2["version"].(float64) != 2 || v2["parent_def_id"] != out["def_id"] || v2["content_sha256"] != out["content_sha256"] {
		t.Fatalf("fork: %v", v2)
	}
}

func TestOutboundWebhookDef_RefusedInsideARun(t *testing.T) {
	tool := outboundFixture(t, crmCreds)
	ctx := tools.WithRunID(routeOperatorCtx("acme"), "run_1")
	for _, op := range []string{"create", "fork", "get", "list", "promote", "retire", "delete"} {
		wantOutboundRefused(t, tool, ctx, `{"op":"`+op+`","name":"crm-alerts","definition":`+crmDef+`}`, "not available inside a run")
	}
}

func TestOutboundWebhookDef_RefusedWithoutTheTenantScope(t *testing.T) {
	tool := outboundFixture(t, crmCreds)
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{TenantID: "acme"})
	ctx = auth.WithPrincipal(ctx, auth.Principal{TenantID: "acme", Subject: "member", Scopes: []string{"runs:create"}})
	wantOutboundRefused(t, tool, ctx, `{"op":"create","name":"crm-alerts","definition":`+crmDef+`}`, auth.ScopeTenant)
}

func TestOutboundWebhookDef_CredentialMustBeStoredForTheURL(t *testing.T) {
	ctx := routeOperatorCtx("acme")
	create := `{"op":"create","name":"crm-alerts","definition":` + crmDef + `}`
	for name, tc := range map[string]struct {
		creds fakeRouteCreds
		want  string
	}{
		"missing":          {fakeRouteCreds{}, `no tenant credential "crm-token"`},
		"unrestricted":     {fakeRouteCreds{"acme/tenant//crm-token": {}}, "not restricted to URLs"},
		"sent nowhere":     {fakeRouteCreds{"acme/tenant//crm-token": restrictedTo()}, "do not cover"},
		"another host":     {fakeRouteCreds{"acme/tenant//crm-token": restrictedTo("https://other.example.com/hooks")}, "do not cover"},
		"a sibling path":   {fakeRouteCreds{"acme/tenant//crm-token": restrictedTo("https://crm.example.com/hooks/alerts-private")}, "do not cover"},
		"one topic only":   {fakeRouteCreds{"acme/tenant//crm-token": restrictedTo("https://crm.example.com/hooks/alerts/mentions")}, "do not cover"},
		"expired":          {fakeRouteCreds{"acme/tenant//crm-token": {AllowedURLs: restrictedTo("https://crm.example.com").AllowedURLs, Expired: true}}, "has expired"},
		"another tenant's": {fakeRouteCreds{"globex/tenant//crm-token": restrictedTo("https://crm.example.com")}, `no tenant credential "crm-token"`},
		"a user's, for a tenant-level definition": {fakeRouteCreds{"acme/user/u1/crm-token": restrictedTo("https://crm.example.com")}, `no tenant credential "crm-token"`},
	} {
		t.Run(name, func(t *testing.T) {
			wantOutboundRefused(t, outboundFixture(t, tc.creds), ctx, create, tc.want)
		})
	}
	// No credential store: a definition that names a credential cannot be
	// checked, so it is refused; one that names none is written.
	bare := outboundFixture(t, nil)
	wantOutboundRefused(t, bare, ctx, create, "no credential store")
	mustOutbound(t, bare, ctx, `{"op":"create","name":"open","definition":{"url":"https://hooks.example.com/in"}}`)
}

func TestOutboundWebhookDef_SigningSecretIsHeldToTheURLToo(t *testing.T) {
	ctx := routeOperatorCtx("acme")
	def := `{"url":"https://crm.example.com/hooks/in","signing_secret":"$cred:other-key"}`
	create := `{"op":"create","name":"signed","definition":` + def + `}`
	// A key stored for another destination must not become this webhook's
	// signing key: the receiver would collect MACs under it.
	wantOutboundRefused(t, outboundFixture(t, fakeRouteCreds{
		"acme/tenant//other-key": restrictedTo("https://bank.example.com"),
	}), ctx, create, "do not cover")
	wantOutboundRefused(t, outboundFixture(t, fakeRouteCreds{
		"acme/tenant//other-key": restrictedTo(),
	}), ctx, create, "do not cover")
	mustOutbound(t, outboundFixture(t, fakeRouteCreds{
		"acme/tenant//other-key": restrictedTo("https://crm.example.com/hooks/in"),
	}), ctx, create)
}

func TestOutboundWebhookDef_UserLevelIsItsOwnNameSpaceAndTakesTheUsersCredential(t *testing.T) {
	creds := fakeRouteCreds{
		"acme/tenant//crm-token":   restrictedTo("https://crm.example.com/hooks"),
		"acme/user/u1/my-token":    restrictedTo("https://u1.example.com"),
		"acme/user/u2/their-token": restrictedTo("https://u1.example.com"),
	}
	tool := outboundFixture(t, creds)
	ctx := routeOperatorCtx("acme")
	tenantLevel := mustOutbound(t, tool, ctx, `{"op":"create","name":"alerts","definition":`+crmDef+`}`)
	userDef := `{"url":"https://u1.example.com/in","auth":{"credential":"$cred:my-token"}}`
	userLevel := mustOutbound(t, tool, ctx, `{"op":"create","name":"alerts","level":"user","user_id":"u1","definition":`+userDef+`}`)
	if userLevel["version"].(float64) != 1 || userLevel["user_id"] != "u1" {
		t.Fatalf("user level: %v", userLevel)
	}
	// u1's runs get u1's; another user's, and a run with no user, the tenant's.
	for user, want := range map[string]any{"u1": userLevel["def_id"], "u2": tenantLevel["def_id"], "": tenantLevel["def_id"]} {
		row, err := tool.Store.OutboundWebhookDefResolve(ctx, "acme", user, "alerts")
		if err != nil || row.DefID != want {
			t.Errorf("resolve for user %q: %v, %v; want %v", user, row.DefID, err, want)
		}
	}
	// A user-level definition may not borrow another user's credential.
	wantOutboundRefused(t, tool, ctx,
		`{"op":"create","name":"borrow","level":"user","user_id":"u1","definition":{"url":"https://u1.example.com/in","auth":{"credential":"$cred:their-token"}}}`,
		`no credential of that user or of the tenant "their-token"`)
	wantOutboundRefused(t, tool, ctx, `{"op":"create","name":"x","level":"user","definition":`+userDef+`}`, "needs user_id")
	wantOutboundRefused(t, tool, ctx, `{"op":"create","name":"x","user_id":"u1","definition":`+userDef+`}`, "only with level user")
}

// The definition is the whole argument here, not an overlay, so this kind is
// not in TestDefOverlay_IsReadAsWrittenOrRefused's table.
func TestOutboundWebhookDef_IsReadAsWrittenOrRefused(t *testing.T) {
	tool := outboundFixture(t, nil)
	for def, want := range map[string]string{
		`{"url":"https://crm.example.com/in","metod":"PUT"}`:                       `unknown key "metod" — did you mean "method"`,
		`{"url":"https://crm.example.com/in","send":{"bodi":1}}`:                   `send: unknown key "bodi"`,
		`{"URL":"https://crm.example.com/in"}`:                                     `Write "url"`,
		`{"url":"https://crm.example.com/in","timeout_ms":1000,"timeout_ms":2000}`: `"timeout_ms" is written twice`,
	} {
		wantOutboundRefused(t, tool, routeOperatorCtx("acme"), `{"op":"create","name":"a","definition":`+def+`}`, want)
	}
}

func TestOutboundWebhookDef_AnotherTenantsVersionIsNotFound(t *testing.T) {
	tool := outboundFixture(t, crmCreds)
	out := mustOutbound(t, tool, routeOperatorCtx("acme"), `{"op":"create","name":"crm-alerts","definition":`+crmDef+`}`)
	id := out["def_id"].(string)
	other := routeOperatorCtx("globex")
	for _, input := range []string{
		`{"op":"get","def_id":"` + id + `"}`,
		`{"op":"promote","def_id":"` + id + `"}`,
		`{"op":"retire","def_id":"` + id + `","retired":true}`,
		`{"op":"delete","def_id":"` + id + `"}`,
		`{"op":"fork","name":"crm-alerts","parent_def_id":"` + id + `"}`,
	} {
		wantOutboundRefused(t, tool, other, input, "not found")
	}
	if _, err := tool.Store.OutboundWebhookDefGet(context.Background(), "acme", id); err != nil {
		t.Fatalf("the version was changed from another tenant: %v", err)
	}
}

func TestOutboundWebhookDef_RefusesUnknownKeysLiteralsAndListedHosts(t *testing.T) {
	ctx := routeOperatorCtx("acme")
	tool := outboundFixture(t, crmCreds, "example.com")
	wantOutboundRefused(t, tool, ctx, `{"op":"create","name":"a","definition":{"url":"https://crm.example.com/in","credental":"$cred:crm-token"}}`, "credental")
	wantOutboundRefused(t, tool, ctx, `{"op":"create","name":"a","definition":{"url":"https://evil.example.org/in"}}`, "outbound_webhooks.hosts")
	wantOutboundRefused(t, tool, ctx, `{"op":"create","name":"a","definition":{"url":"https://notexample.com/in"}}`, "outbound_webhooks.hosts")
	wantOutboundRefused(t, tool, ctx, `{"op":"create","name":"Bad_Name","definition":{"url":"https://crm.example.com/in"}}`, "not a webhook name")
	_, text, isErr := runOutbound(t, tool, ctx, `{"op":"create","name":"a","definition":{"url":"https://crm.example.com/in","auth":{"credential":"sk-live-SECRETVALUE"}}}`)
	if !isErr || strings.Contains(text, "SECRETVALUE") {
		t.Fatalf("a literal secret must be refused without being quoted: %s", text)
	}
	mustOutbound(t, tool, ctx, `{"op":"create","name":"a","definition":{"url":"https://crm.example.com/in"}}`)
}

func TestOutboundWebhookDef_PromoteRechecksTheCredential(t *testing.T) {
	creds := fakeRouteCreds{"acme/tenant//crm-token": restrictedTo("https://crm.example.com/hooks")}
	tool := outboundFixture(t, creds)
	ctx := routeOperatorCtx("acme")
	v1 := mustOutbound(t, tool, ctx, `{"op":"create","name":"crm-alerts","definition":`+crmDef+`}`)
	mustOutbound(t, tool, ctx, `{"op":"fork","name":"crm-alerts","definition":{"url":"https://crm.example.com/hooks/other"}}`)
	// The credential is narrowed after v1 was written; v1 may not come back.
	creds["acme/tenant//crm-token"] = restrictedTo("https://crm.example.com/elsewhere")
	wantOutboundRefused(t, tool, ctx, `{"op":"promote","def_id":"`+v1["def_id"].(string)+`"}`, "do not cover")
}

func TestOutboundWebhookDef_RetireAndDeleteTakeTheNameOutOfService(t *testing.T) {
	tool := outboundFixture(t, crmCreds)
	ctx := routeOperatorCtx("acme")
	v1 := mustOutbound(t, tool, ctx, `{"op":"create","name":"crm-alerts","definition":`+crmDef+`}`)
	id := v1["def_id"].(string)
	mustOutbound(t, tool, ctx, `{"op":"retire","def_id":"`+id+`","retired":true}`)
	if _, err := tool.Store.OutboundWebhookDefResolve(ctx, "acme", "", "crm-alerts"); err == nil {
		t.Fatal("a retired version still resolves")
	}
	list := mustOutbound(t, tool, ctx, `{"op":"list","name":"crm-alerts"}`)
	versions := list["versions"].([]any)
	if len(versions) != 1 || versions[0].(map[string]any)["retired"] != true {
		t.Fatalf("list: %v", list)
	}
	if _, has := versions[0].(map[string]any)["definition"]; has {
		t.Fatal("a listing carries the whole definition")
	}
	mustOutbound(t, tool, ctx, `{"op":"delete","def_id":"`+id+`"}`)
	wantOutboundRefused(t, tool, ctx, `{"op":"get","def_id":"`+id+`"}`, "not found")
	wantOutboundRefused(t, tool, ctx, `{"op":"delete","def_id":"`+id+`"}`, "not found")
}

func TestOutboundWebhookDefBodyValidator_HoldsARestoredBodyToThisHostsRules(t *testing.T) {
	validate := OutboundWebhookDefBodyValidator([]string{"example.com"})
	if err := validate(json.RawMessage(crmDef)); err != nil {
		t.Fatalf("a body create would write is refused: %v", err)
	}
	for name, body := range map[string]string{
		"a host this operator does not list": `{"url":"https://evil.example.org/in"}`,
		"a literal credential":               `{"url":"https://crm.example.com/in","auth":{"credential":"sk-live-1"}}`,
		"an unknown key":                     `{"url":"https://crm.example.com/in","redirect":"https://evil.example.org"}`,
		"http":                               `{"url":"http://crm.example.com/in"}`,
		"not an object":                      `"https://crm.example.com/in"`,
	} {
		if err := validate(json.RawMessage(body)); err == nil {
			t.Errorf("%s: restored", name)
		}
	}
}

func TestOutboundWebhookDef_PromoteAppliesTodaysHostList(t *testing.T) {
	tool := outboundFixture(t, nil)
	ctx := routeOperatorCtx("acme")
	v1 := mustOutbound(t, tool, ctx, `{"op":"create","name":"a","definition":{"url":"https://old.example.org/in"}}`)
	mustOutbound(t, tool, ctx, `{"op":"fork","name":"a","definition":{"url":"https://crm.example.com/in"}}`)
	// The operator narrows the list after v1 was written. v1 may not be
	// made active again, by promote or by retiring and bringing it back.
	tool.Hosts = []string{"example.com"}
	id := v1["def_id"].(string)
	wantOutboundRefused(t, tool, ctx, `{"op":"promote","def_id":"`+id+`"}`, "outbound_webhooks.hosts")
	mustOutbound(t, tool, ctx, `{"op":"retire","def_id":"`+id+`","retired":true}`)
	mustOutbound(t, tool, ctx, `{"op":"retire","def_id":"`+id+`","retired":false}`)
	row, err := tool.Store.OutboundWebhookDefResolve(ctx, "acme", "", "a")
	if err != nil || row.DefID == id {
		t.Fatalf("the refused version resolves: %v, %v", row.DefID, err)
	}
}

func TestOutboundWebhookDef_StoresOnlyWhatWasWritten(t *testing.T) {
	tool := outboundFixture(t, nil)
	out := mustOutbound(t, tool, routeOperatorCtx("acme"), `{"op":"create","name":"a","definition":{"url":"https://crm.example.com/in"}}`)
	got, _ := json.Marshal(out["definition"])
	// No empty auth or send object: the stored body is what a reader sees
	// and what the content hash covers.
	if string(got) != `{"url":"https://crm.example.com/in"}` {
		t.Fatalf("stored definition = %s", got)
	}
}

func TestOutboundWebhookDef_URLCredentialShowsOnlyThePublicURLAndTheName(t *testing.T) {
	ctx := routeOperatorCtx("acme")
	create := `{"op":"create","name":"people-hook","definition":{"url":"https://flows.example.com:443","url_credential":"$cred:hook","modes":["send"]}}`
	tool := outboundFixture(t, fakeRouteCreds{"acme/tenant//hook": restrictedTo("https://flows.example.com")})
	id, _ := mustOutbound(t, tool, ctx, create)["def_id"].(string)
	_, text, isErr := runOutbound(t, tool, ctx, `{"op":"get","def_id":"`+id+`"}`)
	if isErr || !strings.Contains(text, `$cred:hook`) || !strings.Contains(text, `"https://flows.example.com"`) {
		t.Fatalf("get: %s", text)
	}
	wantOutboundRefused(t, outboundFixture(t, fakeRouteCreds{"acme/tenant//hook": restrictedTo("https://other.example.com")}), ctx, create, "do not cover")
	wantOutboundRefused(t, outboundFixture(t, fakeRouteCreds{"acme/tenant//hook": {}}), ctx, create, "not restricted to URLs")
}
