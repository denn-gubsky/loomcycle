package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	lcmcp "github.com/denn-gubsky/loomcycle/internal/api/mcp"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/store"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// brokenHistory fails with what only the operator's log may say.
type brokenHistory struct{ store.ModelConfigStore }

func (brokenHistory) ModelConfigRevisions(context.Context, string, string) ([]store.ModelConfigRow, error) {
	return nil, errors.New("password authentication failed at db.internal:5432")
}

// One script of calls, on every transport: each step answers alike and leaves
// alike state, a refusal and its code included. It runs in open mode, so who may
// call is not its subject; the gates' own tests are.
func TestModelConfig_IsTheSameOnEveryTransport(t *testing.T) {
	type step struct {
		name string
		req  connector.ModelConfigRequest
	}
	rev := func(n int64) *int64 { return &n }
	patch := json.RawMessage(toModelB)
	steps := []step{
		{"get", connector.ModelConfigRequest{Op: "get", Tenant: "acme"}},
		{"try", connector.ModelConfigRequest{Op: "update", Tenant: "acme", Patch: patch, DryRun: true}},
		{"save", connector.ModelConfigRequest{Op: "update", Tenant: "acme", Patch: patch, BaseRevision: rev(0)}},
		{"lost race", connector.ModelConfigRequest{Op: "update", Tenant: "acme", Patch: json.RawMessage(`{"tiers":null}`), BaseRevision: rev(0)}},
		{"no base", connector.ModelConfigRequest{Op: "update", Tenant: "acme", Patch: patch}},
		{"refused", connector.ModelConfigRequest{Op: "update", Tenant: "acme", Patch: json.RawMessage(`{"tiers":{"middle":["nope"]}}`), BaseRevision: rev(1)}},
		{"null takes out", connector.ModelConfigRequest{Op: "update", Tenant: "acme", Patch: json.RawMessage(`{"tiers":{"middle":null}}`), BaseRevision: rev(1)}},
		{"restore", connector.ModelConfigRequest{Op: "restore", Tenant: "acme", Revision: 1, BaseRevision: rev(2)}},
		{"history", connector.ModelConfigRequest{Op: "revisions", Tenant: "acme"}},
		{"one revision", connector.ModelConfigRequest{Op: "revisions", Tenant: "acme", Revision: 1}},
		{"no such revision", connector.ModelConfigRequest{Op: "revisions", Tenant: "acme", Revision: 99}},
		{"policy", connector.ModelConfigRequest{Op: "set_policy", Tenant: "acme", Policy: json.RawMessage(`{"self_service":false}`)}},
		{"policy away", connector.ModelConfigRequest{Op: "set_policy", Tenant: "acme", Policy: json.RawMessage(`null`)}},
		{"test", connector.ModelConfigRequest{Op: "test", Tenant: "acme", Provider: "primary", Model: "model-a"}},
		{"test too soon", connector.ModelConfigRequest{Op: "test", Tenant: "acme", Model: "fast"}},
		{"provider models", connector.ModelConfigRequest{Op: "provider_models", Tenant: "acme", Provider: "primary"}},
		{"delete try", connector.ModelConfigRequest{Op: "delete", Tenant: "acme", DryRun: true}},
		{"delete", connector.ModelConfigRequest{Op: "delete", Tenant: "acme", BaseRevision: rev(3)}},
		{"deployment", connector.ModelConfigRequest{Op: "update", Scope: "deployment", Patch: patch, BaseRevision: rev(0)}},
		{"deployment names a tenant", connector.ModelConfigRequest{Op: "get", Scope: "deployment", Tenant: "acme"}},
	}
	type transport func(t *testing.T, srv *Server, ts *httptest.Server) func(connector.ModelConfigRequest) string
	const failed = 20 // the step after the store broke
	steps = append(steps, step{"store broken", connector.ModelConfigRequest{Op: "revisions", Tenant: "acme"}})
	transports := map[string]transport{"http": modelConfigOverHTTP, "grpc": modelConfigOverGRPC, "mcp": modelConfigOverMCP}
	answers := map[string][]string{}
	for name, open := range transports {
		srv, ts, _ := tenantModelsServer(t)
		call := open(t, srv, ts)
		for i, s := range steps {
			if i == failed {
				srv.modelConfig = modelconfig.NewManager(brokenHistory{srv.store.(store.ModelConfigStore)}, srv.cfg)
			}
			answers[name] = append(answers[name], call(s.req))
		}
	}
	for i, s := range steps {
		want := answers["http"][i]
		for _, name := range []string{"grpc", "mcp"} {
			want := want
			if name == "mcp" {
				_, text, ok := strings.Cut(want, "] ") // it has no code to compare
				if ok {
					want = "refused: " + text
				}
			}
			if got := answers[name][i]; !reflect.DeepEqual(got, want) {
				t.Errorf("%s over %s:\n got %s\nwant %s", s.name, name, got, want)
			}
		}
	}
	for i, wantErr := range map[int]string{3: "changed since base_revision", 4: "needs base_revision", 5: "tiers.middle", 10: "not in the history", 14: "too soon", 19: "names no tenant", failed: "[internal] the model configuration request failed"} {
		if !strings.HasPrefix(answers["http"][i], "refused: ") || !strings.Contains(answers["http"][i], wantErr) {
			t.Errorf("%s = %s, want a refusal saying %q", steps[i].name, answers["http"][i], wantErr)
		}
	}
	for _, i := range []int{0, 1, 2, 6, 7, 8, 9, 11, 12, 13, 15, 16, 17, 18} {
		if strings.HasPrefix(answers["http"][i], "refused: ") {
			t.Errorf("%s: %s", steps[i].name, answers["http"][i])
		}
	}
}

// comparable makes an answer the same whichever moment it was given at.
func comparableModelConfig(t *testing.T, raw []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%v in %s", err, raw)
	}
	var strip func(any)
	strip = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for _, k := range []string{"updated_at", "created_at", "duration_ms"} {
				delete(v, k)
			}
			for _, e := range v {
				strip(e)
			}
		case []any:
			for _, e := range v {
				strip(e)
			}
		}
	}
	strip(v)
	out, _ := json.Marshal(v)
	return string(out)
}

func modelConfigOverHTTP(t *testing.T, _ *Server, ts *httptest.Server) func(connector.ModelConfigRequest) string {
	return func(r connector.ModelConfigRequest) string {
		q := "?scope=" + r.Scope + "&tenant=" + r.Tenant
		body := map[string]any{}
		if r.BaseRevision != nil {
			body["base_revision"] = *r.BaseRevision
		}
		if r.DryRun {
			body["dry_run"] = true
		}
		method, path := http.MethodGet, ""
		switch r.Op {
		case "update":
			method, body["patch"] = http.MethodPatch, r.Patch
		case "delete":
			method = http.MethodDelete
			for k, v := range body {
				q += fmt.Sprintf("&%s=%v", k, v)
			}
		case "revisions":
			path = "/revisions"
			if r.Revision != 0 {
				q += fmt.Sprintf("&revision=%d", r.Revision)
			}
		case "restore":
			method, path, body["revision"] = http.MethodPost, ":restore", r.Revision
		case "test":
			method, path, body["provider"], body["model"] = http.MethodPost, ":test", r.Provider, r.Model
		case "provider_models":
			path = "/providers/" + r.Provider + "/models"
		case "set_policy":
			method, path, body["policy"] = http.MethodPut, "/policy", r.Policy
		}
		var in *bytes.Reader = bytes.NewReader(nil)
		if method != http.MethodGet && method != http.MethodDelete {
			raw, _ := json.Marshal(body)
			in = bytes.NewReader(raw)
		}
		req, _ := http.NewRequest(method, ts.URL+"/v1/_model_config"+path+q, in)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		if resp.StatusCode == http.StatusOK {
			return comparableModelConfig(t, out.Bytes())
		}
		var e struct{ Error, Code string }
		if err := json.Unmarshal(out.Bytes(), &e); err != nil {
			t.Fatalf("%d %s", resp.StatusCode, out.String())
		}
		return "refused: [" + e.Code + "] " + e.Error
	}
}

func modelConfigOverGRPC(t *testing.T, srv *Server, _ *httptest.Server) func(connector.ModelConfigRequest) string {
	client := suggestionsGRPC(t, srv)
	return func(r connector.ModelConfigRequest) string {
		resp, err := client.ModelConfig(context.Background(), &loomcyclepb.ModelConfigRequest{
			Op: r.Op, Scope: r.Scope, Tenant: r.Tenant, BaseRevision: r.BaseRevision, PatchJson: r.Patch, DryRun: r.DryRun,
			Revision: r.Revision, Provider: r.Provider, Model: r.Model, PolicyJson: r.Policy,
		})
		if err != nil {
			reason := ""
			for _, d := range status.Convert(err).Details() {
				if info, ok := d.(*errdetails.ErrorInfo); ok {
					reason = info.GetReason()
				}
			}
			return "refused: [" + reason + "] " + status.Convert(err).Message()
		}
		return comparableModelConfig(t, resp.GetResultJson())
	}
}

func modelConfigOverMCP(t *testing.T, srv *Server, _ *httptest.Server) func(connector.ModelConfigRequest) string {
	mcpSrv := lcmcp.New(lcmcp.Config{Connector: srv, Logger: slog.New(slog.DiscardHandler)})
	return func(r connector.ModelConfigRequest) string {
		args, _ := json.Marshal(r)
		in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"modelconfig","arguments":` + string(args) + "}}\n"
		var out bytes.Buffer
		if err := mcpSrv.Serve(authz.WithMode(context.Background(), authz.ModeCompat), strings.NewReader(in), &out); err != nil {
			t.Fatal(err)
		}
		var resp struct{ Result loommcp.CallToolResult }
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || len(resp.Result.Content) == 0 {
			t.Fatalf("%v in %s", err, out.String())
		}
		text := resp.Result.Content[0].Text
		if !resp.Result.IsError {
			return comparableModelConfig(t, []byte(text))
		}
		// The tool names the op first, and lists the entries after the message.
		text, _, _ = strings.Cut(strings.TrimPrefix(text, "modelconfig "+r.Op+": "), "\n")
		return "refused: " + text
	}
}
