package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// hookedTeam runs one agent state and has a webhook of its own, `github`,
// publishing into its own tenant-scoped `events` channel; its `inbox` is
// user-scoped.
const hookedTeam = `{"entry":"review",
  "local":{"channels":{"events":{"scope":"tenant"},"inbox":{"scope":"user"}},
    "webhooks":{"github":{"channel":"./events","auth":{"signing_secret_env":"LOOMCYCLE_GH_SECRET"}}}},
  "states":[{"state":"review","handler":{"kind":"agent","agent":"reviewer"}},
    {"state":"done","handler":{"kind":"terminal"}}],
  "transitions":[{"from":"review","to":"done","on":"success"}]}`

const hookedTeamWebhook = `{"channel":"./events","auth":{"signing_secret_env":"LOOMCYCLE_GH_SECRET"}}`

// withHook is hookedTeam with its one webhook's body replaced.
func withHook(body string) string {
	return strings.Replace(hookedTeam, hookedTeamWebhook, body, 1)
}

// webhookAuthor is ctx granted what the operator planes grant: any webhook
// definition.
func webhookAuthor(ctx context.Context) context.Context {
	return tools.WithWebhookDefPolicy(ctx, tools.WebhookDefPolicyValue{Scopes: []string{"any"}, SelfName: "operator"})
}

// An author who could create a webhook definition may declare a team's own
// webhook; an agent inside a run, which holds no WebhookDef policy, may not —
// at create, or by forking a team that already has one.
func TestTeamDefCreate_LocalWebhookTakesTheAuthorityToCreateAWebhookDef(t *testing.T) {
	tool, inRun, done := teamDefFixture(t)
	defer done()
	wantRefused(t, teamOp(t, tool, inRun, "create", "hooked", hookedTeam), "an in-run author",
		`local.webhooks["github"]`, "authority to create a webhook definition", "default-deny")

	operator := webhookAuthor(inRun)
	if res := teamOp(t, tool, operator, "create", "hooked", hookedTeam); res.IsError {
		t.Fatalf("an operator may declare a team's own webhook: %s", res.Text)
	}
	wantRefused(t, teamOp(t, tool, inRun, "fork", "hooked", `{"colors":null}`), "an in-run fork carrying the webhook",
		`local.webhooks["github"]`, "authority to create a webhook definition")
	narrow := tools.WithWebhookDefPolicy(inRun, tools.WebhookDefPolicyValue{Scopes: []string{"named:other"}})
	wantRefused(t, teamOp(t, tool, narrow, "fork", "hooked", `{"colors":null}`), "a scope naming another webhook",
		"hooked/github")
	if res := teamOp(t, tool, tools.WithWebhookDefPolicy(inRun, tools.WebhookDefPolicyValue{Scopes: []string{"named:hooked/github"}}),
		"fork", "hooked", `{"colors":null}`); res.IsError {
		t.Fatalf("a scope naming the webhook as <team>/<name> covers it: %s", res.Text)
	}
	// Dropping the webhooks needs no such authority.
	if res := teamOp(t, tool, inRun, "fork", "hooked", `{"local":{"webhooks":{}}}`); res.IsError {
		t.Fatalf("a fork that declares no webhook needs no webhook authority: %s", res.Text)
	}
}

func TestTeamDefCreate_ValidatesALocalWebhookAsAWebhookDef(t *testing.T) {
	tool, base, done := teamDefFixture(t)
	defer done()
	ctx := webhookAuthor(base)
	for _, body := range []string{
		hookedTeamWebhook,
		`{"channel":"./events","auth":{"kind":"hmac","signing_secret_env":"LOOMCYCLE_GH_SECRET","algorithm":"sha256","header":"X-Hub-Signature-256","delivery_id_header":"X-GitHub-Delivery"}}`,
		`{"channel":"./events","auth":{"kind":"bearer","bearer_token_env":"LOOMCYCLE_GL_TOKEN","header":"X-Gitlab-Token"}}`,
		`{"channel":"./events","auth":{"kind":"none"}}`,
		`{"channel":"./events","auth":{"signing_secret_env":"LOOMCYCLE_GH_SECRET"},"payload_mapping":{"user_id":"$.sender.login"}}`,
		`{"channel":"./inbox","auth":{"signing_secret_env":"LOOMCYCLE_GH_SECRET"},"payload_mapping":{"user_id":"$.users[0].id"}}`,
	} {
		if res := teamOp(t, tool, ctx, "create", "hooked", withHook(body)); res.IsError {
			t.Errorf("%s must be accepted: %s", body, res.Text)
		}
	}
	for body, want := range map[string]string{
		`{"channel":"./events"}`: "auth.kind=hmac requires auth.signing_secret_env",
		`{"channel":"./events","auth":{"signing_secret_env":"gh secret"}}`:                              "not a valid env-var name",
		`{"channel":"./events","auth":{"kind":"bearer"}}`:                                               "auth.kind=bearer requires auth.bearer_token_env",
		`{"channel":"./events","auth":{"kind":"none","bearer_token_env":"X"}}`:                          "auth.kind=none forbids",
		`{"channel":"./events","auth":{"kind":"mtls"}}`:                                                 `unknown auth.kind "mtls"`,
		`{"channel":"./events","auth":{"signing_secret_env":"S","algorithm":"sha1"}}`:                   "only sha256",
		`{"channel":"./events","auth":{"signing_secret_env":"S","token":"x"}}`:                          `unknown field "token"`,
		`{"channel":"./ghost","auth":{"signing_secret_env":"S"}}`:                                       `"./ghost" names a channel the team does not declare`,
		`{"channel":"events","auth":{"signing_secret_env":"S"}}`:                                        "must name one of the team's own channels",
		`{"channel":"./inbox","auth":{"signing_secret_env":"S"}}`:                                       "scope=user",
		`{"channel":"./events","auth":{"signing_secret_env":"S"},"payload_mapping":{"goal":"$.x"}}`:     `target "goal": only user_id applies`,
		`{"channel":"./events","auth":{"signing_secret_env":"S"},"payload_mapping":{"user_id":"$..x"}}`: "not a supported JSONPath",
		`{"channel":"./events","auth":{"signing_secret_env":"S"},"payload_mapping":{"user_id":""}}`:     "not a supported JSONPath",
		`{"channel":"./events","auth":{"signing_secret_env":"S"},"payload_mapping":"$.x"}`:              "not a webhook definition",
	} {
		wantRefused(t, teamOp(t, tool, ctx, "create", "hooked", withHook(body)), body, `local.webhooks["github"]`, want)
	}
}

// Every field a WebhookDef takes and a team's own webhook does not is refused
// by name, never dropped.
func TestTeamDefCreate_RefusesEachWebhookDefFieldALocalWebhookDoesNotTake(t *testing.T) {
	tool, base, done := teamDefFixture(t)
	defer done()
	ctx := webhookAuthor(base)
	for field, value := range map[string]string{
		"agent": `"reviewer"`, "team": `"other"`, "vars": `{}`, "delivery": `"spawn"`,
		"sync_response": `{"enabled":true,"timeout_ms":100}`, "on_complete": `[]`,
		"user_credentials": `{"K":"v"}`, "user_credentials_from_env": `{"K":"V"}`,
		"user_tier": `"free"`, "tenant_id": `"globex"`, "metadata": `{}`, "enabled": `true`,
		"rate_limit": `{}`, "body_size_limit_bytes": `10`, "credentials": `{}`,
	} {
		body := `{"channel":"./events","auth":{"signing_secret_env":"S"},"` + field + `":` + value + `}`
		wantRefused(t, teamOp(t, tool, ctx, "create", "hooked", withHook(body)), field,
			`local.webhooks["github"]`, `"`+field+`" is not a field of a team's own webhook`)
	}
}

func TestValidateTeamDefBody_RefusesALocalWebhookThatCouldNotWork(t *testing.T) {
	if err := ValidateTeamDefBody(json.RawMessage(hookedTeam)); err != nil {
		t.Fatalf("a good body must restore: %v", err)
	}
	for _, body := range []string{
		`{"channel":"./events"}`,
		`{"channel":"./ghost","auth":{"signing_secret_env":"S"}}`,
		`{"channel":"./inbox","auth":{"signing_secret_env":"S"}}`,
		`{"channel":"./events","auth":{"signing_secret_env":"S"},"agent":"reviewer"}`,
	} {
		err := ValidateTeamDefBody(json.RawMessage(withHook(body)))
		if err == nil || !strings.Contains(err.Error(), `local.webhooks["github"]`) {
			t.Errorf("%s: a restored body must be refused, got %v", body, err)
		}
	}
}

// A team's own webhook may name its secret as a stored credential, held to a
// WebhookDef's rule: a tenant-level credential of the author's tenant, a
// reference and never a literal; and its env form may not name one of
// loomcycle's own secrets.
func TestTeamDefCreate_ALocalWebhooksStoredSecretIsTheAuthorsTenants(t *testing.T) {
	tool, base, done := teamDefFixture(t)
	defer done()
	sealer, err := credential.NewSealer(base64.StdEncoding.EncodeToString(make([]byte, 32)), "")
	if err != nil {
		t.Fatal(err)
	}
	tool.Credentials = credential.NewEngine(tool.Store, sealer)
	for _, id := range []credential.Identity{
		{TenantID: "acme", Scope: "tenant", Name: "gh-hook"},
		{TenantID: "other", Scope: "tenant", Name: "foreign"},
	} {
		if _, err := tool.Credentials.PutInline(context.Background(), id, "value", nil, &[]string{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	ctx := tools.WithRunIdentity(base, tools.RunIdentityValue{AgentID: "a_test", TenantID: "acme"})
	ctx = webhookAuthor(auth.WithPrincipal(ctx, auth.Principal{TenantID: "acme", Subject: "dev", Scopes: []string{auth.ScopeTenant}}))

	if res := teamOp(t, tool, ctx, "create", "hooked", withHook(`{"channel":"./events","auth":{"secret":"$cred:gh-hook"}}`)); res.IsError {
		t.Fatalf("the author's own credential: %s", res.Text)
	}
	for body, want := range map[string]string{
		`{"channel":"./events","auth":{"secret":"$cred:foreign"}}`:                    `names no tenant-level credential in tenant "acme"`,
		`{"channel":"./events","auth":{"secret":"plain-literal"}}`:                    `auth.secret takes only a stored credential`,
		`{"channel":"./events","auth":{"signing_secret_env":"LOOMCYCLE_AUTH_TOKEN"}}`: `one of loomcycle's own secrets`,
	} {
		wantRefused(t, teamOp(t, tool, ctx, "create", "other-team", withHook(body)), body, `local.webhooks["github"]`, want)
	}
}

// A team's own webhook verifies with a LOOMCYCLE_* variable or a stored
// credential: create and fork refuse another name, and a fork that would carry
// one over replaces it. A restored body is not refused for it.
func TestTeamDefCreate_ALocalWebhooksEnvSecretIsALoomcycleVariable(t *testing.T) {
	tool, base, done := teamDefFixture(t)
	defer done()
	ctx := webhookAuthor(base)
	old := withHook(`{"channel":"./events","auth":{"signing_secret_env":"TEAM_HOOK_SECRET"}}`)
	wantRefused(t, teamOp(t, tool, ctx, "create", "hooked", old), "create",
		`local.webhooks["github"]`, `"TEAM_HOOK_SECRET" cannot verify this webhook`, "LOOMCYCLE_* variable", "auth.secret")
	if err := ValidateTeamDefBody(json.RawMessage(old)); err != nil {
		t.Errorf("restoring a stored team that names it: %v, want it accepted", err)
	}

	// The yaml's own team is written all the same: only its webhook is dead,
	// and the boot log names it.
	rep, err := tool.ReconcileConfigTeams(webhookAuthor(operatorGrants()), configTeams("hooked", old))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Written) != 1 || len(rep.Refused) != 0 {
		t.Fatalf("report = %+v, want the team written", rep)
	}
	tenant := tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "acme"})
	wantRefused(t, teamOp(t, tool, tenant, "fork", "hooked", `{"max_iterations":3}`), "a fork carrying the name over", `"TEAM_HOOK_SECRET" cannot verify this webhook`)
	if res := teamOp(t, tool, tenant, "fork", "hooked", `{"local":{"webhooks":{"github":`+hookedTeamWebhook+`}}}`); res.IsError {
		t.Errorf("a fork that replaces the name: %s", res.Text)
	}
}
