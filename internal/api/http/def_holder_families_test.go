package http

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// TestDefHolder_AMemberCannotReplaceOrRetireWhatAnotherHolds (review finding
// B-1): over the real routes, with a member token, for each trigger, peer and
// backend family. A version an operator or a colleague made active is not a
// member's to replace (create, fork) or to switch off (retire), while a fork
// without promote and everything over the member's own name stay open.
func TestDefHolder_AMemberCannotReplaceOrRetireWhatAnotherHolds(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 1, MaxQueueDepth: 1}}
	cfg.Env.AuthToken = "test-token"
	cfg.Env.OperatorTokenPepper = testTokenPepper
	srv := New(cfg, &stubResolver{}, []tools.Tool{}, concurrency.New(1, 1, time.Second), st)
	srv.SetWebhookDefTool(&builtin.WebhookDef{Store: st, Cfg: cfg})
	srv.SetScheduleDefTool(&builtin.ScheduleDef{Store: st, Cfg: cfg})
	srv.SetA2AAgentDefTool(&builtin.A2AAgentDef{Store: st, Cfg: cfg})
	srv.SetA2AServerCardDefTool(&builtin.A2AServerCardDef{Store: st, Cfg: cfg})
	srv.SetMemoryBackendDefTool(&builtin.MemoryBackendDef{Store: st, Cfg: cfg})
	srv.SetDocumentSourceDefTool(&builtin.DocumentSourceDef{Store: st, Cfg: cfg})
	seedToken(t, st, "lct_op", "acme", "ops", []string{auth.ScopeTenant}, time.Time{})
	member := []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}
	seedToken(t, st, "lct_dev", "acme", "dev", member, time.Time{})
	seedToken(t, st, "lct_carol", "acme", "carol", member, time.Time{})
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)

	for _, f := range []struct{ route, opOverlay, devOverlay string }{
		{"_webhookdef", `{"enabled":true,"delivery":"spawn","agent":"billing","auth":{"signing_secret_env":"LOOMCYCLE_WH_SECRET"}}`, ``},
		{"_scheduledef", `{"agent":"billing","schedule":"0 6 * * *","on_complete":[{"kind":"memory.set","scope":"user","key":"j"}]}`, `{"agent":"billing","schedule":"0 6 * * *","user_id":"dev","on_complete":[{"kind":"memory.set","scope":"user","key":"j"}]}`},
		{"_a2aagentdef", `{"agent_card_url":"https://peer.example.com/card.json"}`, ``},
		{"_a2aservercarddef", `{"exposed_agents":[{"agent_name":"a","skill_id":"s","skill_name":"S"}]}`, ``},
		{"_memorybackenddef", `{"kind":"inprocess"}`, ``},
		{"_documentsourcedef", `{"kind":"git","config":{"base_url":"https://git.example.com/acme/docs.git"}}`, ``},
	} {
		t.Run(f.route, func(t *testing.T) {
			devOverlay := f.devOverlay
			if devOverlay == "" {
				devOverlay = f.opOverlay
			}
			call := func(token, body string) (bool, map[string]any, string) {
				t.Helper()
				req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/"+f.route, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				raw, _ := io.ReadAll(resp.Body)
				var out map[string]any
				_ = json.Unmarshal(raw, &out)
				return resp.StatusCode == http.StatusOK, out, string(raw)
			}
			mustOK := func(what, token, body string) map[string]any {
				t.Helper()
				ok, out, raw := call(token, body)
				if !ok {
					t.Fatalf("%s: %s", what, raw)
				}
				return out
			}
			refused := func(what, holder, body string) {
				t.Helper()
				if ok, _, raw := call("lct_dev", body); ok {
					t.Errorf("a member's %s over a name %s holds was accepted", what, holder)
				} else if !strings.Contains(raw, "held by "+holder) {
					t.Errorf("a member's %s was refused for another reason than the holder: %s", what, raw)
				}
			}
			for _, h := range []struct{ token, holder, name, overlay string }{
				{"lct_op", "an operator", "op-held", f.opOverlay},
				{"lct_carol", "another member", "carol-held", strings.ReplaceAll(devOverlay, `"dev"`, `"carol"`)},
			} {
				id := mustOK(h.holder+"'s create", h.token, fmt.Sprintf(`{"op":"create","name":%q,"overlay":%s}`, h.name, h.overlay))["def_id"]
				refused("create", h.holder, fmt.Sprintf(`{"op":"create","name":%q,"overlay":%s}`, h.name, devOverlay))
				refused("fork", h.holder, fmt.Sprintf(`{"op":"fork","name":%q,"parent_def_id":%q,"overlay":%s}`, h.name, id, devOverlay))
				refused("retire", h.holder, fmt.Sprintf(`{"op":"retire","def_id":%q,"retired":true}`, id))
				if f.route == "_scheduledef" {
					// A hook edit always makes its version the active one.
					refused("add_hook", h.holder, fmt.Sprintf(`{"op":"add_hook","def_id":%q,"hook":{"kind":"memory.set","scope":"user","key":"k"}}`, id))
					refused("remove_hook", h.holder, fmt.Sprintf(`{"op":"remove_hook","def_id":%q,"hook_index":0}`, id))
				}
				mustOK("a member's fork without promote", "lct_dev", fmt.Sprintf(`{"op":"fork","name":%q,"parent_def_id":%q,"promote":false,"overlay":%s}`, h.name, id, devOverlay))
			}
			// Its own name stays the member's, and the operator's to change.
			mustOK("a member's create", "lct_dev", `{"op":"create","name":"mine","overlay":`+devOverlay+`}`)
			own := mustOK("a member's fork of its own", "lct_dev", `{"op":"fork","name":"mine","overlay":`+devOverlay+`}`)["def_id"]
			mustOK("a member's retire of its own", "lct_dev", fmt.Sprintf(`{"op":"retire","def_id":%q,"retired":true}`, own))
			mustOK("an operator's create over a member's", "lct_op", `{"op":"create","name":"mine","overlay":`+f.opOverlay+`}`)
		})
	}
}
