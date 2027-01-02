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
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// TestTriggerDef_AMemberReadsNeitherLiteralsNorAnotherHoldersBody (review
// finding B-2): over the real routes, for a webhook and a schedule. A literal
// credential is answered to nobody, the operator included; a member who does
// not hold the name is not answered the body either, by get, by list, or
// through a fork of it.
func TestTriggerDef_AMemberReadsNeitherLiteralsNorAnotherHoldersBody(t *testing.T) {
	const (
		literal = "dummy-literal-value-1"
		private = "private-agent-name"
	)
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
	member := []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}
	seedToken(t, st, "lct_op", "acme", "ops", []string{auth.ScopeTenant}, time.Time{})
	seedToken(t, st, "lct_dev", "acme", "dev", member, time.Time{})
	seedToken(t, st, "lct_carol", "acme", "carol", member, time.Time{})
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)

	do := func(method, path, token, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	stored := func(route, id string) string {
		t.Helper()
		var body json.RawMessage
		var err error
		if route == "_webhookdef" {
			var r store.WebhookDefRow
			r, err = st.WebhookDefGet(t.Context(), id)
			body = r.Definition
		} else {
			var r store.ScheduleDefRow
			r, err = st.ScheduleDefGet(t.Context(), id)
			body = r.Definition
		}
		if err != nil {
			t.Fatal(err)
		}
		return canonJSON(t, body)
	}

	creds := `"user_credentials":{"jobs":"` + literal + `","slack":"$cred:slack"}`
	for _, f := range []struct{ route, overlay, edit string }{
		{"_webhookdef", `{"enabled":true,"delivery":"spawn","agent":"` + private + `","auth":{"signing_secret_env":"LOOMCYCLE_WH_SECRET"},` + creds + `}`, `{"rate_limit":{"burst":5}}`},
		{"_scheduledef", `{"enabled":true,"agent":"` + private + `","schedule":"0 6 * * *","user_id":"USER",` + creds + `}`, `{"user_id":"dev"}`},
	} {
		t.Run(f.route, func(t *testing.T) {
			call := func(what, token, body string) (map[string]any, string) {
				t.Helper()
				code, raw := do(http.MethodPost, "/v1/"+f.route, token, body)
				if code != http.StatusOK {
					t.Fatalf("%s: %d %s", what, code, raw)
				}
				if strings.Contains(raw, literal) {
					t.Errorf("%s: the literal credential is in the answer: %s", what, raw)
				}
				var out map[string]any
				if err := json.Unmarshal([]byte(raw), &out); err != nil {
					t.Fatal(err)
				}
				return out, raw
			}
			for _, h := range []struct{ token, subject, class string }{{"lct_op", "ops", "operator"}, {"lct_carol", "carol", "member"}} {
				name := "by-" + h.subject
				made, _ := call("create", h.token, fmt.Sprintf(`{"op":"create","name":%q,"description":"why","overlay":%s}`, name, strings.ReplaceAll(f.overlay, "USER", h.subject)))
				id, _ := made["def_id"].(string)
				if !strings.Contains(stored(f.route, id), literal) {
					t.Fatal("the literal was not stored")
				}
				get, list := fmt.Sprintf(`{"op":"get","def_id":%q}`, id), fmt.Sprintf(`{"op":"list","name":%q}`, name)
				for who, token := range map[string]string{"the holder": h.token, "the operator": "lct_op"} {
					for op, body := range map[string]string{"get": get, "list": list} {
						_, raw := call(who+"'s "+op, token, body)
						for _, want := range []string{private, `"slack":"$cred:slack"`, `"masked_credentials":["jobs"]`, "hidden by loomcycle"} {
							if !strings.Contains(raw, want) {
								t.Errorf("%s's %s lacks %s: %s", who, op, want, raw)
							}
						}
					}
				}
				hidden := func(what, token, body string) map[string]any {
					t.Helper()
					out, raw := call(what, token, body)
					for _, bad := range []string{private, "LOOMCYCLE_WH_SECRET", `"` + h.subject + `"`, "why", `"definition"`} {
						if strings.Contains(raw, bad) {
							t.Errorf("%s answers %s: %s", what, bad, raw)
						}
					}
					return out
				}
				got := hidden("a member's get", "lct_dev", get)
				if got["redacted"] != true || got["holder"] != h.class || got["active"] != true || got["name"] != name || got["retired"] != false {
					t.Errorf("a member's get: %v", got)
				}
				hidden("a member's list", "lct_dev", list)

				// A proposal takes the parent's fields over, never its literal,
				// and is no way to read them.
				prop := hidden("a member's proposal", "lct_dev", fmt.Sprintf(`{"op":"fork","name":%q,"promote":false,"overlay":%s}`, name, f.edit))
				propID, _ := prop["def_id"].(string)
				if body := stored(f.route, propID); strings.Contains(body, literal) || !strings.Contains(body, private) || !strings.Contains(body, `"stripped_credentials":["jobs"]`) {
					t.Errorf("the proposal's stored body: %s", body)
				}
				hidden("a member's get of its proposal", "lct_dev", fmt.Sprintf(`{"op":"get","def_id":%q}`, propID))
				if prop["active"] != false {
					t.Errorf("the proposal reads as active: %v", prop)
				}
				if _, raw := call("the holder's get of the proposal", h.token, fmt.Sprintf(`{"op":"get","def_id":%q}`, propID)); !strings.Contains(raw, private) {
					t.Errorf("the holder cannot read what is proposed to it: %s", raw)
				}

				// The holder's edit sends the mask back; the value stays.
				masked := `{"user_credentials":{"jobs":"[literal value hidden by loomcycle]"}}`
				edit := func(token string) (int, string) {
					return do(http.MethodPost, "/v1/"+f.route, token, fmt.Sprintf(`{"op":"fork","name":%q,"parent_def_id":%q,"promote":false,"overlay":%s}`, name, id, masked))
				}
				if code, raw := edit("lct_dev"); code == http.StatusOK || !strings.Contains(raw, "is the mask") {
					t.Errorf("a member's fork that sends the mask: %d %s", code, raw)
				}
				kept, _ := call("the holder's edit", h.token, fmt.Sprintf(`{"op":"fork","name":%q,"overlay":%s}`, name, masked))
				if body := stored(f.route, kept["def_id"].(string)); !strings.Contains(body, literal) || strings.Contains(body, "hidden by") || strings.Contains(body, "capture_disabled") {
					t.Errorf("the holder's edit did not keep the value: %s", body)
				}
				if code, raw := do(http.MethodPost, "/v1/"+f.route, h.token, fmt.Sprintf(`{"op":"create","name":"new-%s","overlay":%s}`, h.subject, strings.ReplaceAll(strings.ReplaceAll(f.overlay, "USER", h.subject), literal, "[literal value hidden by loomcycle]"))); code == http.StatusOK || !strings.Contains(raw, "is the mask") {
					t.Errorf("a create with the mask as a value: %d %s", code, raw)
				}
			}
		})
	}

	// The Schedules page's list names no colleague either.
	if code, raw := do(http.MethodGet, "/v1/_schedules/list-all", "lct_dev", ""); code != http.StatusOK || !strings.Contains(raw, "by-carol") || strings.Contains(raw, `"carol"`) || strings.Contains(raw, `"ops"`) {
		t.Errorf("a member's schedule list: %d %s", code, raw)
	}
	if _, raw := do(http.MethodGet, "/v1/_schedules/list-all", "lct_op", ""); !strings.Contains(raw, `"carol"`) {
		t.Errorf("the operator's schedule list lost the owners: %s", raw)
	}
}
