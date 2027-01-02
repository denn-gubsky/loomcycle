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

// Remedy says what to name instead, and with whose token: a fork lands in the
// tenant of the token that writes it, so one written with another tenant's
// succeeds or not, and leaves this webhook as it is.
func (u UnverifiableWebhook) Remedy() string {
	who, instead := "a tenant operator's or an admin's token", "."
	if u.ActAsUser {
		// The WebhookDef tool drops act_as_user from a version a non-admin writes.
		who = "an admin's token, outside a run"
	}
	if u.TenantID != "" {
		who += fmt.Sprintf(", of tenant %q", u.TenantID)
	} else {
		who = fmt.Sprintf("admin access that has no tenant (open mode, stdio loomcycle mcp, or a principals: admin without a tenant; LOOMCYCLE_AUTH_TOKEN has tenant %q and a minted token always has one)", config.LegacyTenant)
		instead = "; or retire the stored version with any admin's token"
		if u.Team == "" {
			// lookup.ResolveWebhook asks the yaml before the shared tier.
			instead = "; or declare the webhook in the yaml's webhooks: and restart, since the yaml answers before the stored one" + instead
		}
		instead += "."
	}
	value := "a LOOMCYCLE_* variable that is not one of loomcycle's own secrets"
	if u.Team != "" {
		// A TeamDef fork does not promote unless told to, and the webhooks it
		// sends replace the parent's. A delivery goes to the earliest walk that
		// listens, with the version that walk started with.
		return fmt.Sprintf("fork team %q with %s, with promote: true and all of the team's local.webhooks (the list replaces the old one), in which local.webhooks.%s.auth.%s is %s, or auth.secret is a stored credential, \"$cred:<name>\", in its place; it takes effect once the walks running the old version have ended%s",
			u.Team, who, u.Name, u.Field, value, instead)
	}
	fix := fmt.Sprintf("fork it with %s, and set auth.%s to %s", who, u.Field, value)
	if u.ActAsUser { // config.CheckWebhookActAsUser refuses a stored secret
		return fix + " (act_as_user takes no stored credential, and a fork by anyone but an admin drops it)" + instead
	}
	return fix + `, or store the value as a credential and set auth.secret to "$cred:<name>"` + instead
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
// At most limit are returned, and more says how many others there are. A row
// that cannot be read is skipped and named in err; the end of ctx ends the scan,
// and err says so. What was found is returned either way, and with an err more is
// the least there can be.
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
	var unread unreadRows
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
			if ctx.Err() != nil {
				return errors.Join(unread.err(), fmt.Errorf("the scan of webhook definitions was cut short: %w", ctx.Err()))
			}
			unread.add(fmt.Errorf("read webhook definition %q of tenant %q: %w", n.Name, n.TenantID, err))
			continue
		}
		w, ok := webhookFromActiveRow(row)
		if !ok || w.Inert() {
			continue
		}
		f(UnverifiableWebhook{TenantID: n.TenantID, Name: n.Name, ActAsUser: w.ActAsUser}, w.WithProviderDefaults().Auth)
	}
	return unread.err()
}

// unreadRows collects the rows a scan could not read: the first few by name, so
// that a store that fails throughout does not make one endless log line.
type unreadRows struct {
	errs []error
	more int
}

func (u *unreadRows) add(err error) {
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf): // deleted since it was listed
	case len(u.errs) < 10:
		u.errs = append(u.errs, err)
	default:
		u.more++
	}
}

func (u *unreadRows) err() error {
	if u.more > 0 {
		return errors.Join(append(u.errs, fmt.Errorf("and %d more", u.more))...)
	}
	return errors.Join(u.errs...)
}

// storedTeamWebhookAuths calls f with the auth of each webhook a stored team
// that may still be walked declares as its own.
func storedTeamWebhookAuths(ctx context.Context, s UnverifiableStore, f func(UnverifiableWebhook, config.WebhookAuth)) error {
	names, err := s.TeamDefListNames(ctx)
	if err != nil {
		return fmt.Errorf("list team definitions: %w", err)
	}
	var unread unreadRows
	for _, n := range names {
		if n.ActiveDefID == "" || n.ActiveRetired {
			continue
		}
		row, err := s.TeamDefGet(ctx, n.ActiveDefID)
		if err != nil {
			if ctx.Err() != nil {
				return errors.Join(unread.err(), fmt.Errorf("the scan of team definitions was cut short: %w", ctx.Err()))
			}
			unread.add(fmt.Errorf("read team definition %q of tenant %q: %w", n.Name, n.TenantID, err))
			continue
		}
		if n.TenantID == "" && row.BootstrappedFromStatic {
			continue
		}
		auths := config.TeamDefinitionWebhookAuths(row.Definition)
		for _, name := range slices.Sorted(maps.Keys(auths)) {
			f(UnverifiableWebhook{TenantID: n.TenantID, Team: n.Name, Name: name}, auths[name])
		}
	}
	return unread.err()
}
