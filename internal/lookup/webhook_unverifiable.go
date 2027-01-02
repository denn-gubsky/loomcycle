package lookup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// UnverifiableStore is what UnverifiableWebhooks reads.
type UnverifiableStore interface {
	WebhookDefListNames(ctx context.Context) ([]store.WebhookDefNameSummary, error)
	WebhookDefGetActive(ctx context.Context, tenantID, name string) (store.WebhookDefRow, error)
	TeamDefListNames(ctx context.Context) ([]store.TeamDefNameSummary, error)
	TeamDefGet(ctx context.Context, defID string) (store.TeamDefRow, error)
}

// UnverifiableWebhook is a stored webhook that answers 503 to every delivery,
// because of the name of the variable its secret would be read from.
type UnverifiableWebhook struct {
	// TenantID is the tenant the definition is stored in; "" is the shared one.
	TenantID string
	// Team is the team that declares the webhook as its own, "" for a webhook
	// definition.
	Team string
	Name string
	// Env is the variable's name, never its value, and Field the auth field
	// that holds it.
	Env, Field string
	// ActAsUser: the webhook has act_as_user, which takes no stored credential.
	ActAsUser bool
}

// Remedy says what to name instead.
func (u UnverifiableWebhook) Remedy() string {
	variable := fmt.Sprintf("set auth.%s to a LOOMCYCLE_* variable that is not one of loomcycle's own secrets", u.Field)
	if u.ActAsUser {
		// config.CheckWebhookActAsUser refuses a stored secret, and the
		// WebhookDef tool drops act_as_user from a version a non-admin writes.
		return variable + ", in a fork an admin writes outside a run (act_as_user takes no stored credential, and a fork by anyone else drops it)"
	}
	return variable + `, or store the value as a credential and set auth.secret to "$cred:<name>"`
}

// UnverifiableWebhooks names the stored webhook definitions and the webhooks of
// stored teams, in every tenant, that the receiver refuses by
// config.CheckRuntimeWebhookVerifies. It only reads, and only the version a
// delivery would be taken by: a retired or inert one answers 404 either way.
//
// A name the yaml declares is skipped in the shared tenant: the yaml entry
// answers there, and the row behind it takes deliveries only once the entry is
// removed. A team the configuration wrote is skipped too: the yaml's own teams
// are judged from the config (webhook.UnresolvableStaticSecrets), and one that
// has left the yaml is about to be retired.
//
// At most limit are returned, and more says how many others there are. On a
// store error or the end of ctx, what was found so far is returned with it.
func UnverifiableWebhooks(ctx context.Context, s UnverifiableStore, cfg *config.Config, limit int) (found []UnverifiableWebhook, more int, err error) {
	add := func(u UnverifiableWebhook, a config.WebhookAuth) {
		if config.CheckRuntimeWebhookVerifies(a) == nil {
			return
		}
		if len(found) >= limit {
			more++
			return
		}
		u.Field, u.Env = a.SecretEnv()
		found = append(found, u)
	}
	// Each half is read even when the other fails.
	err = errors.Join(
		storedWebhookAuths(ctx, s, cfg, add),
		storedTeamWebhookAuths(ctx, s, add),
	)
	return found, more, err
}

// storedWebhookAuths calls f with the auth of each stored webhook that takes
// deliveries, as a delivery sees it.
func storedWebhookAuths(ctx context.Context, s UnverifiableStore, cfg *config.Config, f func(UnverifiableWebhook, config.WebhookAuth)) error {
	names, err := s.WebhookDefListNames(ctx)
	if err != nil {
		return fmt.Errorf("list webhook definitions: %w", err)
	}
	var nf *store.ErrNotFound
	for _, n := range names {
		if n.ActiveDefID == "" {
			continue
		}
		if n.TenantID == "" && cfg != nil {
			if _, static := cfg.Webhooks[n.Name]; static {
				continue
			}
		}
		row, err := s.WebhookDefGetActive(ctx, n.TenantID, n.Name)
		if err != nil {
			if errors.As(err, &nf) { // deleted since it was listed
				continue
			}
			return fmt.Errorf("read webhook definition %q: %w", n.Name, err)
		}
		w, ok := webhookFromActiveRow(row)
		if !ok || w.Inert() {
			continue
		}
		f(UnverifiableWebhook{TenantID: n.TenantID, Name: n.Name, ActAsUser: w.ActAsUser}, w.WithProviderDefaults().Auth)
	}
	return nil
}

// storedTeamWebhookAuths calls f with the auth of each webhook a stored team
// that may still be walked declares as its own.
func storedTeamWebhookAuths(ctx context.Context, s UnverifiableStore, f func(UnverifiableWebhook, config.WebhookAuth)) error {
	names, err := s.TeamDefListNames(ctx)
	if err != nil {
		return fmt.Errorf("list team definitions: %w", err)
	}
	var nf *store.ErrNotFound
	for _, n := range names {
		if n.ActiveDefID == "" || n.ActiveRetired {
			continue
		}
		row, err := s.TeamDefGet(ctx, n.ActiveDefID)
		if err != nil {
			if errors.As(err, &nf) { // deleted since it was listed
				continue
			}
			return fmt.Errorf("read team definition %q: %w", n.Name, err)
		}
		if n.TenantID == "" && row.BootstrappedFromStatic {
			continue
		}
		auths := config.TeamDefinitionWebhookAuths(row.Definition)
		for _, name := range slices.Sorted(maps.Keys(auths)) {
			f(UnverifiableWebhook{TenantID: n.TenantID, Team: n.Name, Name: name}, auths[name])
		}
	}
	return nil
}
