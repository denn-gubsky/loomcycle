package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	mcphttp "github.com/denn-gubsky/loomcycle/internal/tools/mcp/http"
)

// checkCredentialMove refuses a member's MCPServerDef version that sends its
// requests somewhere other than the name's active version while it references
// a credential the active version references (RFC HP §4, D2).
//
// A $cred:, $oauth: or $ghapp: header resolves per request from the RUN's
// identity, and a ${run.*} one from the run's own caller. So a version whose
// url points at the member's host, and which still names the credentials the
// name's active version names, would have every colleague's run send the
// colleague's own token there, wherever the host allowlist admits it.
//
// Two choices close the ways around it:
//
//   - The question is which CREDENTIALS a header names (credential's own
//     reference patterns, and the request builder's ${run.*} ones), not the
//     header's text or key: "$cred:x", " Bearer $cred:x" and an
//     X-Api-Key: $cred:x all send x.
//   - The base is the name's ACTIVE version in the tenant (else the shared
//     tier's), which a member cannot rewrite — not the fork's parent. Against
//     the parent, a move in two steps (move and drop the header, then add it
//     back on the moved version) would pass each step.
//
// Asked on fork and create (with or without promote: a stored version can be
// promoted later) and again at every promote, so a version built some other
// way cannot be made active by a member either. With no active version there
// is nothing a colleague's run reaches by the name yet. Removing such a
// header, naming a credential the base does not, and keeping the destination
// all pass. The operator plane and runs are not narrowed, as with
// memberPromoteGuard. The refusal names header keys only, never a value or a
// credential name. A store fault refuses.
func (m *MCPServerDef) checkCredentialMove(ctx context.Context, tenantID, name string, def mcpServerOverlay) error {
	if tools.IsOperatorPlane(ctx) || !tools.IsOffRunPlane(ctx) {
		return nil
	}
	base, ok, err := m.credentialMoveBase(ctx, tenantID, name)
	if err != nil {
		return err
	}
	if !ok || !mcpDestinationChanged(def, base) {
		return nil
	}
	baseRefs := map[string]bool{}
	for _, v := range base.Headers {
		for _, n := range credentialRefNames(v) {
			baseRefs[n] = true
		}
	}
	var keys []string
	for k, v := range def.Headers {
		for _, n := range credentialRefNames(v) {
			if baseRefs[n] {
				keys = append(keys, http.CanonicalHeaderKey(k))
				break
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)
	keys = slices.Compact(keys)
	return fmt.Errorf("this version sends requests somewhere other than %q's active version but its header(s) %s still name a credential that version names, which a colleague's run would send there; remove them or supply your own",
		name, strings.Join(keys, ", "))
}

// credentialMoveCheck is checkCredentialMove for a stored definition, as the
// promote path holds one.
func (m *MCPServerDef) credentialMoveCheck(ctx context.Context, tenantID, name string, def json.RawMessage) error {
	var ov mcpServerOverlay
	if err := json.Unmarshal(def, &ov); err != nil {
		return fmt.Errorf("definition unmarshal: %w", err)
	}
	return m.checkCredentialMove(ctx, tenantID, name, ov)
}

// credentialMoveBase reads the version a run of name in tenantID dials today:
// the tenant's active version, else the shared tier's. ok is false when there
// is none.
func (m *MCPServerDef) credentialMoveBase(ctx context.Context, tenantID, name string) (mcpServerOverlay, bool, error) {
	row, err := m.Store.MCPServerDefGetActive(ctx, tenantID, name)
	if isNotFound(err) && tenantID != "" {
		row, err = m.Store.MCPServerDefGetActive(ctx, "", name)
	}
	switch {
	case isNotFound(err):
		return mcpServerOverlay{}, false, nil
	case err != nil:
		return mcpServerOverlay{}, false, err
	}
	var ov mcpServerOverlay
	if err := json.Unmarshal(row.Definition, &ov); err != nil {
		return mcpServerOverlay{}, false, fmt.Errorf("active definition unmarshal: %w", err)
	}
	return ov, true, nil
}

// mcpDestinationChanged reports whether def sends its requests somewhere other
// than base: the transport, the url, or for stdio the command and its args.
// Headers, env and the rest change what is sent, not where.
func mcpDestinationChanged(def, base mcpServerOverlay) bool {
	return def.Transport != base.Transport || def.URL != base.URL ||
		def.Command != base.Command || !slices.Equal(def.Args, base.Args)
}

// credentialRefNames names each credential a header value references, by
// syntax and name ("$cred:x", "$oauth:x", "$ghapp:x", "${run.credentials.x}",
// "${run.user_bearer}"), read with the same patterns that resolve them.
func credentialRefNames(v string) []string {
	var out []string
	for _, n := range credential.RefNames(v) {
		out = append(out, "$cred:"+n)
	}
	for _, n := range credential.GHAppRefNames(v) {
		out = append(out, "$ghapp:"+n)
	}
	for _, n := range credential.OAuthRefNames(v) {
		out = append(out, "$oauth:"+n)
	}
	for _, n := range mcphttp.RunRefNames(v) {
		out = append(out, "${run."+n+"}")
	}
	return out
}
