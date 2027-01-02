package lookup_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlite"
)

func scanStore(t *testing.T) *sqlite.Store {
	t.Helper()
	s, err := sqlite.Open(filepath.Join(t.TempDir(), "scan.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// putWebhook stores a version and makes it the active one.
func putWebhook(t *testing.T, s *sqlite.Store, tenant, name, body string, fromYaml bool) store.WebhookDefRow {
	t.Helper()
	row, err := s.WebhookDefCreate(context.Background(), store.WebhookDefRow{
		DefID: fmt.Sprintf("wh_%s_%s_%d", tenant, name, len(body)), Name: name, TenantID: tenant,
		Definition: json.RawMessage(body), BootstrappedFromStatic: fromYaml})
	if err == nil {
		err = s.WebhookDefSetActive(context.Background(), tenant, name, row.DefID, "", store.DefPromoter{})
	}
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func putTeam(t *testing.T, s *sqlite.Store, tenant, name, webhooks string, fromYaml bool) store.TeamDefRow {
	t.Helper()
	row, err := s.TeamDefCreate(context.Background(), store.TeamDefRow{
		DefID: "td_" + tenant + "_" + name, Name: name, TenantID: tenant,
		Definition: json.RawMessage(`{"local":{"webhooks":` + webhooks + `}}`), BootstrappedFromStatic: fromYaml})
	if err == nil {
		err = s.TeamDefSetActive(context.Background(), tenant, name, row.DefID, "", store.TeamDefPromoter{})
	}
	if err != nil {
		t.Fatal(err)
	}
	return row
}

const unlistedHMAC = `{"enabled":true,"auth":{"signing_secret_env":"GH_SECRET"}}`

// The scan names what the receiver refuses, in every tenant, and nothing a
// delivery would not reach.
func TestUnverifiableWebhooks_NamesStoredWebhooksADeliveryRefuses(t *testing.T) {
	s := scanStore(t)
	ctx := context.Background()
	putWebhook(t, s, "acme", "hmac", unlistedHMAC, false)
	// gitlab's defaults make the kind bearer, so bearer_token_env is read.
	putWebhook(t, s, "acme", "provider", `{"enabled":true,"provider":"gitlab","auth":{"bearer_token_env":"GL_TOKEN","signing_secret_env":"LOOMCYCLE_X"}}`, false)
	putWebhook(t, s, "beta", "user", `{"enabled":true,"act_as_user":true,"auth":{"signing_secret_env":"GH_SECRET"}}`, false)
	putWebhook(t, s, "", "own", `{"enabled":true,"auth":{"signing_secret_env":"LOOMCYCLE_AUTH_TOKEN"}}`, false)
	putWebhook(t, s, "", "left-the-yaml", unlistedHMAC, true)
	putTeam(t, s, "acme", "triage", `{"b":{"auth":{"signing_secret_env":"T_SECRET"}},"a":{"auth":{"signing_secret_env":"LOOMCYCLE_T"}}}`, false)

	// None of these is refused for its variable's name.
	putWebhook(t, s, "acme", "good", `{"enabled":true,"auth":{"signing_secret_env":"LOOMCYCLE_X"}}`, false)
	putWebhook(t, s, "acme", "stored", `{"enabled":true,"auth":{"secret":"$cred:s"}}`, false)
	putWebhook(t, s, "acme", "off", `{"auth":{"signing_secret_env":"GH_SECRET"}}`, false)
	putWebhook(t, s, "", "in-the-yaml", unlistedHMAC, true)
	putWebhook(t, s, "acme", "fixed", unlistedHMAC, false)
	putWebhook(t, s, "acme", "fixed", `{"enabled":true,"auth":{"signing_secret_env":"LOOMCYCLE_FIXED"}}`, false)
	if err := s.WebhookDefSetRetired(ctx, putWebhook(t, s, "acme", "retired", unlistedHMAC, false).DefID, true); err != nil {
		t.Fatal(err)
	}
	putTeam(t, s, "", "yaml-team", `{"h":{"auth":{"signing_secret_env":"T_SECRET"}}}`, true)
	if err := s.TeamDefSetRetired(ctx, putTeam(t, s, "acme", "retired", `{"h":{"auth":{"signing_secret_env":"T_SECRET"}}}`, false).DefID, true); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Webhooks: map[string]config.Webhook{"in-the-yaml": {Enabled: true}}}
	got, more, err := lookup.UnverifiableWebhooks(ctx, s, cfg, 50)
	if err != nil || more != 0 {
		t.Fatalf("more %d, err %v", more, err)
	}
	want := []lookup.UnverifiableWebhook{
		{Name: "left-the-yaml", Env: "GH_SECRET", Field: "signing_secret_env"},
		{Name: "own", Env: "LOOMCYCLE_AUTH_TOKEN", Field: "signing_secret_env"},
		{TenantID: "acme", Name: "hmac", Env: "GH_SECRET", Field: "signing_secret_env"},
		{TenantID: "acme", Name: "provider", Env: "GL_TOKEN", Field: "bearer_token_env"},
		{TenantID: "beta", Name: "user", Env: "GH_SECRET", Field: "signing_secret_env", ActAsUser: true},
		{TenantID: "acme", Team: "triage", Name: "b", Env: "T_SECRET", Field: "signing_secret_env"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestUnverifiableWebhooks_StopsListingAtTheLimit(t *testing.T) {
	s := scanStore(t)
	for i := range 5 {
		putWebhook(t, s, "acme", fmt.Sprintf("w%d", i), unlistedHMAC, false)
	}
	got, more, err := lookup.UnverifiableWebhooks(context.Background(), s, nil, 2)
	if len(got) != 2 || more != 3 || err != nil {
		t.Errorf("%d listed, %d more, err %v; want 2, 3, nil", len(got), more, err)
	}
}

// webhooksUnreadable fails the webhook half of the scan.
type webhooksUnreadable struct{ *sqlite.Store }

func (webhooksUnreadable) WebhookDefGetActive(context.Context, string, string) (store.WebhookDefRow, error) {
	return store.WebhookDefRow{}, errors.New("disk gone")
}

func TestUnverifiableWebhooks_AStoreErrorStillNamesWhatWasRead(t *testing.T) {
	s := scanStore(t)
	putWebhook(t, s, "acme", "hmac", unlistedHMAC, false)
	putTeam(t, s, "acme", "triage", `{"h":{"auth":{"signing_secret_env":"T_SECRET"}}}`, false)
	got, _, err := lookup.UnverifiableWebhooks(context.Background(), webhooksUnreadable{s}, nil, 50)
	if err == nil || !strings.Contains(err.Error(), "disk gone") {
		t.Errorf("err = %v, want the store's", err)
	}
	if len(got) != 1 || got[0].Team != "triage" {
		t.Errorf("got %+v, want the team's webhook", got)
	}
}

func TestUnverifiableWebhook_RemedyOffersNoStoredCredentialWithActAsUser(t *testing.T) {
	u := lookup.UnverifiableWebhook{Field: "signing_secret_env"}
	if r := u.Remedy(); !strings.Contains(r, "LOOMCYCLE_*") || !strings.Contains(r, "$cred:") {
		t.Errorf("remedy = %q, want both ways", r)
	}
	u.ActAsUser = true
	if r := u.Remedy(); !strings.Contains(r, "LOOMCYCLE_*") || strings.Contains(r, "$cred:") || !strings.Contains(r, "admin") {
		t.Errorf("act_as_user remedy = %q, want only a LOOMCYCLE_* variable, by an admin", r)
	}
}
