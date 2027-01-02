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
	// A tenant's own row answers before the yaml's webhook of the same name.
	putWebhook(t, s, "acme", "in-the-yaml", unlistedHMAC, false)
	// One of loomcycle's own secrets, outside the LOOMCYCLE_* names.
	putWebhook(t, s, "beta", "pg", `{"enabled":true,"auth":{"signing_secret_env":"PG_DSN"}}`, false)
	putTeam(t, s, "acme", "triage", `{"b":{"auth":{"signing_secret_env":"T_SECRET"}},"a":{"auth":{"signing_secret_env":"LOOMCYCLE_T"}}}`, false)

	// None of these is refused for its variable's name.
	putWebhook(t, s, "acme", "good", `{"enabled":true,"auth":{"signing_secret_env":"LOOMCYCLE_X"}}`, false)
	putWebhook(t, s, "acme", "stored", `{"enabled":true,"auth":{"secret":"$cred:s"}}`, false)
	putWebhook(t, s, "acme", "none", `{"enabled":true,"auth":{"kind":"none","signing_secret_env":"GH_SECRET"}}`, false)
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
		{TenantID: "acme", Name: "in-the-yaml", Env: "GH_SECRET", Field: "signing_secret_env"},
		{TenantID: "acme", Name: "provider", Env: "GL_TOKEN", Field: "bearer_token_env"},
		{TenantID: "beta", Name: "pg", Env: "PG_DSN", Field: "signing_secret_env"},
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

// rowsUnreadable fails to read the rows named bad.
type rowsUnreadable struct{ *sqlite.Store }

func (s rowsUnreadable) WebhookDefGetActive(ctx context.Context, tenant, name string) (store.WebhookDefRow, error) {
	if strings.HasPrefix(name, "bad") {
		return store.WebhookDefRow{}, errors.New("disk gone")
	}
	return s.Store.WebhookDefGetActive(ctx, tenant, name)
}

func (s rowsUnreadable) TeamDefGet(ctx context.Context, id string) (store.TeamDefRow, error) {
	if strings.Contains(id, "bad") {
		return store.TeamDefRow{}, errors.New("disk gone")
	}
	return s.Store.TeamDefGet(ctx, id)
}

func TestUnverifiableWebhooks_AnUnreadableRowHidesNoOther(t *testing.T) {
	s := scanStore(t)
	const hooks = `{"h":{"auth":{"signing_secret_env":"T_SECRET"}}}`
	for i := range 12 { // more than are named one by one
		putWebhook(t, s, "acme", fmt.Sprintf("bad%02d", i), unlistedHMAC, false)
	}
	putWebhook(t, s, "acme", "later", unlistedHMAC, false)
	putTeam(t, s, "beta", "bad", hooks, false)
	putTeam(t, s, "beta", "later", hooks, false)
	got, _, err := lookup.UnverifiableWebhooks(context.Background(), rowsUnreadable{s}, nil, 50)
	if len(got) != 2 || got[0].Name != "later" || got[1].Team != "later" {
		t.Errorf("got %+v, want the webhook and the team after the unreadable ones", got)
	}
	for _, want := range []string{`"bad00" of tenant "acme"`, "and 2 more", `"bad" of tenant "beta"`, "disk gone"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to hold %s", err, want)
		}
	}
}

// expires ends the scan's context at the row named last, and fails to read the
// others. after counts the rows read once the context has ended.
type expires struct {
	rowsUnreadable
	cancel context.CancelFunc
	after  *int
}

func (s expires) WebhookDefGetActive(ctx context.Context, tenant, name string) (store.WebhookDefRow, error) {
	if ctx.Err() != nil {
		*s.after++
	}
	if name == "last" {
		s.cancel()
		return store.WebhookDefRow{}, ctx.Err()
	}
	return s.rowsUnreadable.WebhookDefGetActive(ctx, tenant, name)
}

func (s expires) TeamDefGet(ctx context.Context, id string) (store.TeamDefRow, error) {
	if ctx.Err() != nil {
		*s.after++
	}
	if strings.Contains(id, "last") {
		s.cancel()
		return store.TeamDefRow{}, ctx.Err()
	}
	return s.rowsUnreadable.TeamDefGet(ctx, id)
}

// The end of the context ends the scan and is said, also when more rows were
// unreadable before it than are named.
func TestUnverifiableWebhooks_TheEndOfTheContextEndsTheScan(t *testing.T) {
	for _, half := range []string{"webhook", "team"} {
		s := scanStore(t)
		for i := range 12 {
			if half == "webhook" {
				putWebhook(t, s, "acme", fmt.Sprintf("bad%02d", i), unlistedHMAC, false)
			} else {
				putTeam(t, s, "acme", fmt.Sprintf("bad%02d", i), `{}`, false)
			}
		}
		if half == "webhook" {
			putWebhook(t, s, "acme", "last", unlistedHMAC, false)
			putWebhook(t, s, "acme", "later", unlistedHMAC, false)
		} else {
			putTeam(t, s, "acme", "last", `{}`, false)
			putTeam(t, s, "acme", "later", `{}`, false)
		}
		ctx, cancel := context.WithCancel(context.Background())
		after := 0
		_, _, err := lookup.UnverifiableWebhooks(ctx, expires{rowsUnreadable{s}, cancel, &after}, nil, 50)
		cancel()
		if want := "the scan of " + half + " definitions was cut short"; !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), want) || after != 0 {
			t.Errorf("%s: %d rows read after the end, err %v; want 0 and %q", half, after, err, want)
		}
	}
}

// A fork lands in the tenant of the token that writes it, and a team's fork
// replaces the webhooks it sends and promotes only when told to.
func TestUnverifiableWebhook_RemedySaysWhatToSetAndWithWhoseToken(t *testing.T) {
	const credential, yaml, retire = "$cred:", "the yaml's webhooks:", "retire the stored version"
	shared := []string{"has no tenant", "open mode", "stdio loomcycle mcp", `LOOMCYCLE_AUTH_TOKEN has tenant "default"`, "minted token", retire}
	for _, c := range []struct {
		name      string
		u         lookup.UnverifiableWebhook
		want, not []string
	}{
		{"a tenant's", lookup.UnverifiableWebhook{TenantID: "acme"},
			[]string{`a tenant operator's or an admin's token, of tenant "acme"`, "set auth.signing_secret_env", credential}, []string{yaml, retire, "promote"}},
		{"a tenant's, act_as_user", lookup.UnverifiableWebhook{TenantID: "acme", ActAsUser: true},
			[]string{`an admin's token, outside a run, of tenant "acme"`}, []string{credential, "operator's"}},
		{"shared", lookup.UnverifiableWebhook{}, append([]string{yaml, credential}, shared...), []string{"operator's"}},
		{"shared, act_as_user", lookup.UnverifiableWebhook{ActAsUser: true}, append([]string{yaml}, shared...), []string{credential}},
		{"a tenant's team", lookup.UnverifiableWebhook{TenantID: "acme", Team: "triage"},
			[]string{`fork team "triage"`, `of tenant "acme"`, "promote: true", "all of the team's local.webhooks", "once the walks running the old version have ended", "local.webhooks.h.auth.signing_secret_env", credential}, []string{yaml, retire}},
		{"a shared team", lookup.UnverifiableWebhook{Team: "triage"},
			append([]string{`fork team "triage"`, "promote: true"}, shared...), []string{yaml}},
	} {
		c.u.Name, c.u.Field = "h", "signing_secret_env"
		r := c.u.Remedy()
		for _, w := range append(c.want, "LOOMCYCLE_* variable") {
			if !strings.Contains(r, w) {
				t.Errorf("%s: remedy lacks %q: %s", c.name, w, r)
			}
		}
		for _, w := range c.not {
			if strings.Contains(r, w) {
				t.Errorf("%s: remedy holds %q: %s", c.name, w, r)
			}
		}
	}
}
