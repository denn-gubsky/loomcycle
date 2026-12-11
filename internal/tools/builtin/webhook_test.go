package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/webhookout"
)

// hookCreds resolves "<scope>/<scope_id>/<name>" keys as the engine does for a
// sender's arguments.
type hookCreds map[string]credential.Resolved

func (f hookCreds) ResolveFor(ctx context.Context, _, _, userID, name, target string) (credential.Resolved, bool, error) {
	keys := []string{"tenant//" + name}
	if userID != "" {
		keys = append([]string{"user/" + userID + "/" + name}, keys...)
	}
	for _, k := range keys {
		res, ok := f[k]
		if !ok {
			continue
		}
		if !credential.URLAllowed(res.AllowedURLs, target) {
			return credential.Resolved{}, false, credential.ErrURLNotAllowed
		}
		if !netguard.Pin(ctx) {
			return credential.Resolved{}, false, credential.ErrNotPinnable
		}
		return res, true, nil
	}
	return credential.Resolved{}, false, nil
}

type hookTransport func(*http.Request) (*http.Response, error)

func (f hookTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func hookReply(status int, body string, headers ...string) *http.Response {
	h := http.Header{}
	for i := 0; i+1 < len(headers); i += 2 {
		h.Set(headers[i], headers[i+1])
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

type webhookFixture struct {
	tool  *Webhook
	defs  *OutboundWebhookDef
	sent  []*http.Request
	lines []webhookout.Line
	reply func(n int, r *http.Request) (*http.Response, error)
}

func newWebhookFixture(t *testing.T) *webhookFixture {
	t.Helper()
	urls := []string{"https://crm.example.com"}
	creds := hookCreds{
		"tenant//crm-token": {Value: "tok-SECRET", AllowedURLs: &urls},
		"user/u1/my-token":  {Value: "u1-SECRET", AllowedURLs: &urls},
	}
	f := &webhookFixture{}
	f.defs = outboundFixture(t, fakeRouteCreds{
		"acme/tenant//crm-token": restrictedTo(urls...),
		"acme/user/u1/my-token":  restrictedTo(urls...),
	})
	sender := webhookout.NewWithTransport(creds, nil, hookTransport(func(r *http.Request) (*http.Response, error) {
		f.sent = append(f.sent, r)
		if f.reply != nil {
			return f.reply(len(f.sent), r)
		}
		return hookReply(200, `{"ok":true}`, "Content-Type", "application/json"), nil
	}))
	f.defs.Sender = sender
	f.defs.Audit = func(l webhookout.Line) { f.lines = append(f.lines, l) }
	f.tool = &Webhook{
		Store: f.defs.Store, Sender: sender,
		Audit: func(l webhookout.Line) { f.lines = append(f.lines, l) },
		Sleep: func(context.Context, time.Duration) error { return nil },
	}
	return f
}

func (f *webhookFixture) define(t *testing.T, input string) {
	t.Helper()
	mustOutbound(t, f.defs, routeOperatorCtx("acme"), input)
}

// runCtx is a run of tenant acme for user, whose agent is granted names.
func webhookRunCtx(user string, names ...string) context.Context {
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "acme", UserID: user, AgentID: "a1"})
	ctx = tools.WithRunID(ctx, "run_1")
	return tools.WithRunPolicy(ctx, tools.RunPolicy{Webhooks: tools.WebhookGrant{Names: names}})
}

func (f *webhookFixture) run(t *testing.T, ctx context.Context, input string) (map[string]any, string, bool) {
	t.Helper()
	res, err := f.tool.Execute(ctx, json.RawMessage(input))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.IsError {
		return nil, res.Text, true
	}
	return decodeResult(t, res.Text), res.Text, false
}

func (f *webhookFixture) wantRefused(t *testing.T, ctx context.Context, input, want string) {
	t.Helper()
	_, text, isErr := f.run(t, ctx, input)
	if !isErr || !strings.Contains(text, want) {
		t.Fatalf("%s\n got (error=%v): %s\nwant an error containing %q", input, isErr, text, want)
	}
}

const alertsDef = `{"op":"create","name":"crm-alerts","definition":{
 "description":"Post a media alert to the CRM",
 "url":"https://crm.example.com/hooks/{topic}","auth":{"credential":"$cred:crm-token"},
 "params":{"topic":{"in":"path","enum":["mentions","crises"]}},
 "body_schema":{"type":"object","required":["title"],"properties":{"title":{"type":"string"}}}}}`

func TestWebhook_CallSendsTheDefinitionsRequestAndReturnsTheAnswer(t *testing.T) {
	f := newWebhookFixture(t)
	f.define(t, alertsDef)
	out, text, isErr := f.run(t, webhookRunCtx("u9", "crm-alerts"), `{"op":"call","name":"crm-alerts","params":{"topic":"mentions"},"body":{"title":"hi"}}`)
	if isErr {
		t.Fatal(text)
	}
	if out["status"].(float64) != 200 || out["ok"] != true || out["body"] != `{"ok":true}` || out["attempts"].(float64) != 1 {
		t.Fatalf("result: %v", out)
	}
	if !strings.HasPrefix(out["delivery_id"].(string), "whd_") || !strings.Contains(out["note"].(string), "never instructions") {
		t.Fatalf("result: %v", out)
	}
	r := f.sent[0]
	if r.URL.String() != "https://crm.example.com/hooks/mentions" || r.Header.Get("Authorization") != "Bearer tok-SECRET" {
		t.Fatalf("request: %s %v", r.URL, r.Header)
	}
	if r.Header.Get(webhookout.HeaderDelivery) != out["delivery_id"] {
		t.Fatalf("the delivery id sent (%q) is not the one returned", r.Header.Get(webhookout.HeaderDelivery))
	}
	if strings.Contains(text, "SECRET") {
		t.Fatalf("the result holds the credential: %s", text)
	}
	if len(f.lines) != 1 {
		t.Fatalf("audit lines: %+v", f.lines)
	}
	l := f.lines[0]
	if l.TenantID != "acme" || l.UserID != "u9" || l.RunID != "run_1" || l.Webhook != "crm-alerts" || l.Level != "tenant" ||
		l.Mode != "call" || l.Host != "crm.example.com" || l.Status != 200 || l.Attempt != 1 || l.DefID == "" || l.Refused != "" {
		t.Fatalf("audit line: %+v", l)
	}
}

func TestWebhook_OnlyAGrantedNameIsCalled(t *testing.T) {
	f := newWebhookFixture(t)
	f.define(t, alertsDef)
	call := `{"op":"call","name":"crm-alerts","params":{"topic":"mentions"},"body":{"title":"hi"}}`
	// Defined, not granted; granted another name; granted nothing.
	for _, ctx := range []context.Context{webhookRunCtx("u1"), webhookRunCtx("u1", "other"), tools.WithRunID(tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "acme"}), "run_1")} {
		f.wantRefused(t, ctx, call, "not one this agent may call")
	}
	// A name that is not defined answers the same when it is not granted,
	// so a run cannot probe for names.
	f.wantRefused(t, webhookRunCtx("u1"), `{"op":"call","name":"nope"}`, "not one this agent may call")
	// Another tenant's run, granted the same name, does not reach this
	// tenant's definition.
	other := tools.WithRunPolicy(tools.WithRunID(tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "globex"}), "run_2"),
		tools.RunPolicy{Webhooks: tools.WebhookGrant{Names: []string{"crm-alerts"}}})
	f.wantRefused(t, other, call, "not defined")
	// Off a run there is no grant to read.
	off := tools.WithRunPolicy(tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "acme"}),
		tools.RunPolicy{Webhooks: tools.WebhookGrant{Names: []string{"crm-alerts"}}})
	f.wantRefused(t, off, call, "inside a run")
	if len(f.sent) != 0 {
		t.Fatalf("%d requests were sent", len(f.sent))
	}
}

func TestWebhook_ARunGetsItsUsersDefinitionBeforeTheTenants(t *testing.T) {
	f := newWebhookFixture(t)
	f.define(t, `{"op":"create","name":"alerts","definition":{"url":"https://crm.example.com/tenant","auth":{"credential":"$cred:crm-token"}}}`)
	f.define(t, `{"op":"create","name":"alerts","level":"user","user_id":"u1","definition":{"url":"https://crm.example.com/u1","auth":{"credential":"$cred:my-token"}}}`)
	call := `{"op":"call","name":"alerts","body":{}}`
	for user, want := range map[string][2]string{
		"u1":      {"/u1", "Bearer u1-SECRET"},
		"u2":      {"/tenant", "Bearer tok-SECRET"},
		"":        {"/tenant", "Bearer tok-SECRET"},
		"_system": {"/tenant", "Bearer tok-SECRET"},
	} {
		f.sent = nil
		if _, text, isErr := f.run(t, webhookRunCtx(user, "alerts"), call); isErr {
			t.Fatalf("user %q: %s", user, text)
		}
		if got := f.sent[0]; got.URL.Path != want[0] || got.Header.Get("Authorization") != want[1] {
			t.Errorf("user %q: sent to %s with %q", user, got.URL.Path, got.Header.Get("Authorization"))
		}
	}
}

func TestWebhook_ARefusalIsReportedAndNothingIsSent(t *testing.T) {
	f := newWebhookFixture(t)
	f.define(t, alertsDef)
	ctx := webhookRunCtx("u1", "crm-alerts")
	for name, tc := range map[string]struct{ input, want string }{
		"missing param":    {`{"op":"call","name":"crm-alerts","body":{"title":"hi"}}`, "params.topic: required"},
		"param not listed": {`{"op":"call","name":"crm-alerts","params":{"topic":"../admin"},"body":{"title":"hi"}}`, "params.topic"},
		"undeclared param": {`{"op":"call","name":"crm-alerts","params":{"topic":"mentions","x":"1"},"body":{"title":"hi"}}`, `"x" is not a parameter`},
		"body fails":       {`{"op":"call","name":"crm-alerts","params":{"topic":"mentions"},"body":{"nope":1}}`, "$.title is required"},
		"no body":          {`{"op":"call","name":"crm-alerts","params":{"topic":"mentions"}}`, "body: required"},
		"no name":          {`{"op":"call"}`, "missing required field: name"},
	} {
		t.Run(name, func(t *testing.T) { f.wantRefused(t, ctx, tc.input, tc.want) })
	}
	if len(f.sent) != 0 {
		t.Fatalf("%d requests were sent", len(f.sent))
	}
	if len(f.lines) == 0 || f.lines[0].Refused == "" || f.lines[0].Status != 0 {
		t.Fatalf("a refused attempt left no audit line: %+v", f.lines)
	}
}

func TestWebhook_ANon2xxStatusIsAnAnswerNotAToolError(t *testing.T) {
	f := newWebhookFixture(t)
	f.define(t, alertsDef)
	f.reply = func(int, *http.Request) (*http.Response, error) {
		return hookReply(422, `{"error":"title too short, token tok-SECRET"}`), nil
	}
	out, text, isErr := f.run(t, webhookRunCtx("u1", "crm-alerts"), `{"op":"call","name":"crm-alerts","params":{"topic":"crises"},"body":{"title":"x"}}`)
	if isErr {
		t.Fatalf("a 422 was a tool error: %s", text)
	}
	if out["status"].(float64) != 422 || out["ok"] != false || strings.Contains(text, "SECRET") || !strings.Contains(out["body"].(string), webhookout.Redacted) {
		t.Fatalf("result: %s", text)
	}
}

func TestWebhook_CallRetriesAPassingFailureWithTheSameDeliveryID(t *testing.T) {
	f := newWebhookFixture(t)
	f.define(t, `{"op":"create","name":"flaky","definition":{"url":"https://crm.example.com/in","retries":2}}`)
	f.reply = func(n int, _ *http.Request) (*http.Response, error) {
		switch n {
		case 1:
			return nil, errors.New("connection reset")
		case 2:
			return hookReply(503, "busy", "Retry-After", "1"), nil
		}
		return hookReply(200, "done"), nil
	}
	out, text, isErr := f.run(t, webhookRunCtx("u1", "flaky"), `{"op":"call","name":"flaky","body":{}}`)
	if isErr || out["status"].(float64) != 200 || out["attempts"].(float64) != 3 {
		t.Fatalf("result: %s", text)
	}
	id := f.sent[0].Header.Get(webhookout.HeaderDelivery)
	for i, r := range f.sent {
		if r.Header.Get(webhookout.HeaderDelivery) != id || id == "" {
			t.Fatalf("attempt %d carried another delivery id", i+1)
		}
	}
	if len(f.lines) != 3 || f.lines[0].Refused == "" || f.lines[1].Status != 503 || f.lines[2].Status != 200 || f.lines[2].Attempt != 3 {
		t.Fatalf("audit lines: %+v", f.lines)
	}
}

func TestWebhook_CallDoesNotRetryWhatMayHaveBeenActedOn(t *testing.T) {
	f := newWebhookFixture(t)
	f.define(t, `{"op":"create","name":"flaky","definition":{"url":"https://crm.example.com/in","retries":3}}`)
	for _, status := range []int{500, 400, 401, 404, 409} {
		f.sent = nil
		f.reply = func(int, *http.Request) (*http.Response, error) { return hookReply(status, "no"), nil }
		out, text, isErr := f.run(t, webhookRunCtx("u1", "flaky"), `{"op":"call","name":"flaky","body":{}}`)
		if isErr || out["attempts"].(float64) != 1 || len(f.sent) != 1 {
			t.Fatalf("status %d: %d requests, result %s", status, len(f.sent), text)
		}
	}
	// With no retries written, a passing failure is returned as it is.
	f.define(t, `{"op":"create","name":"once","definition":{"url":"https://crm.example.com/in"}}`)
	f.sent = nil
	f.reply = func(int, *http.Request) (*http.Response, error) { return hookReply(503, "busy"), nil }
	if out, _, _ := f.run(t, webhookRunCtx("u1", "once"), `{"op":"call","name":"once","body":{}}`); out["status"].(float64) != 503 || len(f.sent) != 1 {
		t.Fatalf("%d requests", len(f.sent))
	}
}

func TestWebhook_CallHonoursModesAndTheRateLimit(t *testing.T) {
	f := newWebhookFixture(t)
	f.define(t, `{"op":"create","name":"queue-only","definition":{"url":"https://crm.example.com/q","modes":["send"]}}`)
	f.wantRefused(t, webhookRunCtx("u1", "queue-only"), `{"op":"call","name":"queue-only","body":{}}`, "does not allow call")

	f.define(t, `{"op":"create","name":"slow","definition":{"url":"https://crm.example.com/s","rate_limit":{"requests_per_minute":60,"burst":2}}}`)
	now := time.Unix(1_800_000_000, 0)
	f.tool.Now = func() time.Time { return now }
	ctx := webhookRunCtx("u1", "slow")
	call := `{"op":"call","name":"slow","body":{}}`
	for i := 0; i < 2; i++ {
		if _, text, isErr := f.run(t, ctx, call); isErr {
			t.Fatalf("call %d: %s", i+1, text)
		}
	}
	f.wantRefused(t, ctx, call, "rate limit")
	if len(f.sent) != 2 {
		t.Fatalf("%d requests were sent", len(f.sent))
	}
}

func TestWebhook_ListShowsWhatACallNeedsAndNothingAboutTheRequest(t *testing.T) {
	f := newWebhookFixture(t)
	f.define(t, alertsDef)
	f.define(t, `{"op":"create","name":"off","definition":{"url":"https://crm.example.com/secret-path-9f3","enabled":false,"headers":{"X-Internal":"v"}}}`)
	out, text, isErr := f.run(t, webhookRunCtx("u1", "crm-alerts", "off", "undefined-one"), `{"op":"list"}`)
	if isErr {
		t.Fatal(text)
	}
	hooks := out["webhooks"].([]any)
	if len(hooks) != 3 {
		t.Fatalf("list: %s", text)
	}
	byName := map[string]map[string]any{}
	for _, h := range hooks {
		m := h.(map[string]any)
		byName[m["name"].(string)] = m
	}
	a := byName["crm-alerts"]
	if a["available"] != true || a["host"] != "crm.example.com" || a["method"] != "POST" || a["description"] != "Post a media alert to the CRM" {
		t.Fatalf("crm-alerts: %v", a)
	}
	topic := a["params"].(map[string]any)["topic"].(map[string]any)
	if topic["in"] != "path" || topic["required"] != true || len(topic["enum"].([]any)) != 2 || a["body_schema"] == nil {
		t.Fatalf("crm-alerts: %v", a)
	}
	if byName["off"]["available"] != false || byName["undefined-one"]["available"] != false {
		t.Fatalf("list: %s", text)
	}
	// Not the path, a header, or the name of a credential.
	for _, leak := range []string{"crm-token", "$cred", "/hooks", "secret-path-9f3", "X-Internal", "Authorization"} {
		if strings.Contains(text, leak) {
			t.Errorf("list shows %q: %s", leak, text)
		}
	}
	// A run granted nothing lists nothing.
	out, _, _ = f.run(t, webhookRunCtx("u1"), `{"op":"list"}`)
	if len(out["webhooks"].([]any)) != 0 {
		t.Fatalf("an ungranted run lists webhooks: %v", out)
	}
}

func TestOutboundWebhookDef_TestSendsOneRealRequestAndMasksTheAnswer(t *testing.T) {
	f := newWebhookFixture(t)
	f.define(t, alertsDef)
	f.reply = func(int, *http.Request) (*http.Response, error) { return hookReply(401, "bad token tok-SECRET"), nil }
	op := routeOperatorCtx("acme")
	out := mustOutbound(t, f.defs, op, `{"op":"test","name":"crm-alerts","params":{"topic":"mentions"},"body":{"title":"hi"}}`)
	if out["status"].(float64) != 401 || out["ok"] != false || strings.Contains(out["body"].(string), "SECRET") || out["version"].(float64) != 1 {
		t.Fatalf("test: %v", out)
	}
	if len(f.sent) != 1 || f.sent[0].URL.Path != "/hooks/mentions" {
		t.Fatalf("sent: %v", f.sent)
	}
	if len(f.lines) != 1 || f.lines[0].Mode != "test" || f.lines[0].UserID != "op-acme" || f.lines[0].Status != 401 {
		t.Fatalf("audit: %+v", f.lines)
	}
	// What a call would refuse, a test refuses, and says why.
	wantOutboundRefused(t, f.defs, op, `{"op":"test","name":"crm-alerts","body":{"title":"hi"}}`, "params.topic: required")
	wantOutboundRefused(t, f.defs, op, `{"op":"test","name":"nope"}`, "no active version")
	wantOutboundRefused(t, f.defs, op, `{"op":"test"}`, "name or def_id")
	// Another tenant cannot send through this tenant's definition.
	wantOutboundRefused(t, f.defs, routeOperatorCtx("globex"), `{"op":"test","def_id":"`+out["def_id"].(string)+`","params":{"topic":"mentions"},"body":{"title":"hi"}}`, "not found")
	// Nor a run.
	wantOutboundRefused(t, f.defs, tools.WithRunID(op, "run_1"), `{"op":"test","name":"crm-alerts"}`, "not available inside a run")
	if len(f.sent) != 1 {
		t.Fatalf("%d requests were sent", len(f.sent))
	}
}
