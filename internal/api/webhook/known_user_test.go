package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

func TestReceiver_RequireKnownUser_StartsOnlyForAnActiveUser(t *testing.T) {
	const secret = "shhh"
	active := func(_ context.Context, tenant, subject string) (bool, error) {
		if subject == "broken" {
			return false, errors.New("store down")
		}
		return tenant == "acme" && subject == "alice", nil
	}
	for name, tc := range map[string]struct {
		require bool
		lookup  func(context.Context, string, string) (bool, error)
		body    string
		want    int
	}{
		"an active user":              {true, active, `{"user":"alice"}`, http.StatusAccepted},
		"no such user":                {true, active, `{"user":"mallory"}`, http.StatusBadRequest},
		"no user named":               {true, active, `{}`, http.StatusBadRequest},
		"the lookup fails":            {true, active, `{"user":"broken"}`, http.StatusServiceUnavailable},
		"no lookup wired":             {true, nil, `{"user":"alice"}`, http.StatusServiceUnavailable},
		"off, the name is not looked": {false, active, `{"user":"mallory"}`, http.StatusAccepted},
	} {
		t.Run(name, func(t *testing.T) {
			fr := &fakeRunner{runID: "run-1", agentID: "agent-1"}
			rec := newTestReceiver(t, map[string]config.Webhook{"w": {
				Enabled: true, Agent: "worker", TenantID: "acme", RequireKnownUser: tc.require,
				Auth:           config.WebhookAuth{Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET"},
				PayloadMapping: map[string]string{"user_id": "$.user"},
			}}, fr, nil, map[string]string{"WH_SECRET": secret}, []string{"WH_SECRET"}, time.Unix(1_700_000_000, 0))
			rec.userActive = tc.lookup
			h := http.Header{}
			h.Set("X-Hub-Signature-256", githubSig(secret, []byte(tc.body)))
			w := doPost(rec, "w", []byte(tc.body), h)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d; body=%s", w.Code, tc.want, w.Body.String())
			}
			if started := tc.want == http.StatusAccepted; fr.called != started {
				t.Errorf("a run started: %v, want %v", fr.called, started)
			}
			dry := triageDo(triageServer(t, rec, triageTokens), http.MethodPost, "/v1/_webhooks/w/test", triageAdminBearer, []byte(tc.body), h)
			var res testResult
			if err := json.Unmarshal(dry.Body.Bytes(), &res); err != nil || dry.Code != http.StatusOK {
				t.Fatalf("dry-run: %d %s", dry.Code, dry.Body.String())
			}
			if res.WouldAccept != (tc.want == http.StatusAccepted) {
				t.Errorf("the dry-run says would_accept %v (%s) of a delivery answered %d", res.WouldAccept, res.Verdict, tc.want)
			}
		})
	}
}
