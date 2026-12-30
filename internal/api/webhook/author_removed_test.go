package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// Whatever a webhook delivers, a correctly signed delivery to a disabled
// author's starts nothing, and the operator's views say why. A standing
// author's is accepted, and a definition with no recorded author (the
// operator's yaml) is not asked about.
func TestReceiver_TheAuthorsAccountDecidesEveryDelivery(t *testing.T) {
	op := &authz.SubjectRef{TenantID: "acme", Subject: "op", Class: "tenant"}
	hooks := map[string]func(*config.Webhook){
		"spawn":   func(w *config.Webhook) { w.Delivery, w.Agent, w.Team, w.Vars = "spawn", "worker", "", nil },
		"channel": func(w *config.Webhook) { w.Delivery, w.Channel, w.Team, w.Vars = "channel", "inbox", "", nil },
		"team":    func(*config.Webhook) {},
		"sync":    func(w *config.Webhook) { *w = syncHook() },
	}
	authored := time.Unix(1_600_000_000, 0)
	disabled := func(_ context.Context, a *authz.SubjectRef, since time.Time) (string, error) {
		if a.TenantID != "acme" || a.Subject != "op" || !since.Equal(authored) {
			t.Errorf("asked about %+v as of %v, want the author acme/op as of %v", a, since, authored)
		}
		return "user disabled", nil
	}
	for name, tc := range map[string]struct {
		author  *authz.SubjectRef
		check   runner.TriggerAuthorCheck
		want    int
		verdict string
	}{
		"disabled": {op, disabled, http.StatusForbidden, verdictRejectedAuthorRemoved},
		"unreadable": {op, func(context.Context, *authz.SubjectRef, time.Time) (string, error) {
			return "", errors.New("store down")
		}, http.StatusServiceUnavailable, verdictRejectedAuthorLookup},
		"standing":           {op, func(context.Context, *authz.SubjectRef, time.Time) (string, error) { return "", nil }, http.StatusAccepted, verdictAccepted},
		"no recorded author": {nil, disabled, http.StatusAccepted, verdictAccepted},
	} {
		for delivery, shape := range hooks {
			t.Run(name+"/"+delivery, func(t *testing.T) {
				wh := teamHook()
				shape(&wh)
				wh.ACLOwner, wh.DefCreatedAt = tc.author, authored
				teams, pub, docs := &fakeTeams{}, &fakePublisher{}, &fakeDocSync{done: make(chan struct{}, 1)}
				rec, fr := newTeamReceiver(t, wh, teams, nil)
				rec.publisher, rec.docSync, rec.authorRemoved = pub, docs, tc.check
				body := []byte(`{"ref":"refs/heads/main"}`)
				code, _ := signedTeamPost(rec, body, "d-1")
				if code != tc.want {
					t.Fatalf("answer = %d, want %d", code, tc.want)
				}
				if delivery == "sync" && code == http.StatusAccepted {
					select {
					case <-docs.done:
					case <-time.After(5 * time.Second):
						t.Fatal("the sync never ran")
					}
				}
				docs.mu.Lock()
				synced := len(docs.calls) > 0
				docs.mu.Unlock()
				if started := fr.called || pub.called || synced || len(teams.started()) > 0; started != (tc.want == http.StatusAccepted) {
					t.Errorf("the delivery started something: %v", started)
				}
				if got := lastVerdict(t, rec); got.Verdict != tc.verdict {
					t.Errorf("recorded verdict %q, want %q", got.Verdict, tc.verdict)
				}

				h := http.Header{}
				h.Set("X-Hub-Signature-256", githubSig(teamSecret, body))
				dry := triageDo(triageServer(t, rec, triageTokens), http.MethodPost, "/v1/_webhooks/pr/test", triageAdminBearer, body, h)
				var res testResult
				if err := json.Unmarshal(dry.Body.Bytes(), &res); err != nil || res.Verdict != tc.verdict || res.WouldAccept != (tc.want == http.StatusAccepted) {
					t.Errorf("dry-run = %d %s, want verdict %q", dry.Code, dry.Body.String(), tc.verdict)
				}
			})
		}
	}
}
