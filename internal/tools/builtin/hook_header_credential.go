package builtin

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
)

// A webhook hook sends a header credential only when the credential's
// allowed_urls cover the hook's url, whoever wrote the hook. The dispatcher
// holds every call to that (hooks.Dispatcher); the checks here refuse a
// definition that could never be called, when it is written, for each place a
// hook is written in: a HookDef, and an inline webhook of an agent, a team or
// a channel.

// storedRef is one reference to a credential that may or may not be
// restricted to URLs. An $oauth: one always is, so it is not listed.
type storedRef struct {
	label string // as written: "$cred:<name>"
	name  string
}

func storedRefs(s string) []storedRef {
	var out []storedRef
	for _, n := range credential.RefNames(s) {
		out = append(out, storedRef{"$cred:" + n, n})
	}
	for _, n := range credential.GHAppRefNames(s) {
		out = append(out, storedRef{"$ghapp:" + n, n})
	}
	return out
}

// headerCredentialRefusal checks the credentials headers name against url,
// from metadata of tenantID's own credentials. at prefixes the refusal. With
// mustExist, a name the tenant does not hold is refused; without, it is left
// to the call: it may be a user's or an agent's own credential, or one stored
// later, and the call checks whichever it resolves to.
func headerCredentialRefusal(ctx context.Context, creds *PeerCredentials, tenantID, at string, headers map[string]string, url string, mustExist bool) error {
	for _, header := range slices.Sorted(maps.Keys(headers)) {
		for _, ref := range storedRefs(headers[header]) {
			at := fmt.Sprintf("%s[%q] %s", at, header, ref.label)
			found, restricted, covers, err := creds.restrictedFor(ctx, tenantID, ref.name, url)
			switch {
			case err != nil:
				return fmt.Errorf("%s: the credential could not be read", at)
			case !found && mustExist:
				return fmt.Errorf("%s names no tenant-level credential in tenant %q; store it first, with allowed_urls that cover the hook's url", at, tenantID)
			case found && !restricted:
				return fmt.Errorf("%s has no allowed_urls, and a hook sends a credential only to a url they cover; store it again with allowed_urls that cover the hook's url", at)
			case found && !covers:
				return fmt.Errorf("%s: the credential's allowed_urls do not cover the hook's url", at)
			}
		}
	}
	return nil
}

// HookCredentialRefusal is that check for the inline webhooks of e, written
// into a definition of tenantID. A HookDef e names was checked when it was
// written.
func HookCredentialRefusal(ctx context.Context, creds *PeerCredentials, tenantID string, e hooks.EventHooks) error {
	for _, event := range slices.Sorted(maps.Keys(e)) {
		for _, entry := range e[event] {
			if entry.Inline == nil {
				continue
			}
			at := fmt.Sprintf("hooks: %s: %q: headers", event, entry.Inline.Name)
			if err := headerCredentialRefusal(ctx, creds, tenantID, at, entry.Inline.Headers, entry.Inline.URL, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// toolHookCredentialRefusal is HookCredentialRefusal for a definition's
// event hooks and its tools' hooks.
func toolHookCredentialRefusal(ctx context.Context, creds *PeerCredentials, tenantID string, e hooks.EventHooks, t hooks.ToolHooks) error {
	if err := HookCredentialRefusal(ctx, creds, tenantID, e); err != nil {
		return err
	}
	for _, tool := range slices.Sorted(maps.Keys(t)) {
		if err := HookCredentialRefusal(ctx, creds, tenantID, t[tool]); err != nil {
			return fmt.Errorf("tool %s: %w", tool, err)
		}
	}
	return nil
}
