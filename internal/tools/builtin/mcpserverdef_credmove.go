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
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	mcphttp "github.com/denn-gubsky/loomcycle/internal/tools/mcp/http"
)

// checkCredentialMove refuses a member's MCPServerDef version that sends its
// requests somewhere other than a base version while it references a
// credential the base references (RFC HP §4, D2).
//
// A $cred:, $oauth: or $ghapp: header resolves per request from the RUN's
// identity, and a ${run.*} one from the run's own caller. So a version whose
// url points at the member's host, and which still names the credentials its
// base names, would have every colleague's run send the colleague's own token
// there, wherever the host allowlist admits it.
//
// What closes the ways around it:
//
//   - The question is which CREDENTIALS a header names (credentialRefNames),
//     not its text or key: "$cred:x", " Bearer $cred:x", an X-Api-Key:
//     $cred:x, a name only a ${run.*} fallback supplies, and the two
//     spellings of the run's bearer all send the same secret.
//   - The bases are versions the member cannot rewrite, never the parent
//     alone (a two-step move would pass each step): the name's ACTIVE
//     version in the tenant (else the shared tier's), and the nearest
//     OPERATOR-authored version in the candidate's lineage. The second
//     covers a name the member holds: promoting a moved version with no
//     references would make it the active base, and the next fork could add
//     them back at the new host. A version is matched against every base.
//
// Asked on fork and create (with or without promote: a stored version can be
// promoted later) and again at every promote, so a version built some other
// way cannot be made active by a member either. With no base there is
// nothing a colleague's run reaches by the name yet. Removing such a header,
// naming a credential no base names, and keeping a base's destination all
// pass. The operator plane and runs are not narrowed, as with
// memberPromoteGuard. The refusal names header keys only, never a value or a
// credential name. A store fault refuses.
func (m *MCPServerDef) checkCredentialMove(ctx context.Context, tenantID, name, parentDefID string, def mcpServerOverlay) error {
	if tools.IsOperatorPlane(ctx) || !tools.IsOffRunPlane(ctx) {
		return nil
	}
	var bases []mcpServerOverlay
	if active, ok, err := m.credentialMoveBase(ctx, tenantID, name); err != nil {
		return err
	} else if ok {
		bases = append(bases, active)
	}
	if anc, ok, err := m.operatorAncestor(ctx, parentDefID); err != nil {
		return err
	} else if ok {
		bases = append(bases, anc)
	}
	var keys []string
	for _, base := range bases {
		if !mcpDestinationChanged(def, base) {
			continue
		}
		baseRefs := map[string]bool{}
		for _, v := range base.Headers {
			for _, n := range credentialRefNames(v) {
				baseRefs[n] = true
			}
		}
		for k, v := range def.Headers {
			for _, n := range credentialRefNames(v) {
				if baseRefs[n] {
					keys = append(keys, http.CanonicalHeaderKey(k))
					break
				}
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)
	keys = slices.Compact(keys)
	return fmt.Errorf("this version sends requests somewhere other than a version of %q you cannot rewrite, but its header(s) %s still name a credential that version names, which a colleague's run would send there; remove them or supply your own",
		name, strings.Join(keys, ", "))
}

// credentialMoveCheck is checkCredentialMove for a stored definition, as the
// promote path holds one.
func (m *MCPServerDef) credentialMoveCheck(ctx context.Context, row store.MCPServerDefRow) error {
	var ov mcpServerOverlay
	if err := json.Unmarshal(row.Definition, &ov); err != nil {
		return fmt.Errorf("definition unmarshal: %w", err)
	}
	return m.checkCredentialMove(ctx, row.TenantID, row.Name, row.ParentDefID, ov)
}

// maxLineageWalk bounds the ancestor walk; a lineage deeper than this is
// judged against the active version alone.
const maxLineageWalk = 64

// operatorAncestor walks up from defID (inclusive) to the nearest version an
// operator authored (its operator_authored bit). ok is false when the lineage
// has none within maxLineageWalk, or defID is "". Row authorship by subject is
// not recorded, so a version by another member is not told apart from the
// caller's own; an operator's is.
func (m *MCPServerDef) operatorAncestor(ctx context.Context, defID string) (mcpServerOverlay, bool, error) {
	seen := map[string]bool{}
	for i := 0; defID != "" && !seen[defID] && i < maxLineageWalk; i++ {
		seen[defID] = true
		row, err := m.Store.MCPServerDefGet(ctx, defID)
		switch {
		case isNotFound(err):
			return mcpServerOverlay{}, false, nil
		case err != nil:
			return mcpServerOverlay{}, false, err
		}
		var ov mcpServerOverlay
		if err := json.Unmarshal(row.Definition, &ov); err != nil {
			return mcpServerOverlay{}, false, fmt.Errorf("ancestor definition unmarshal: %w", err)
		}
		if ov.OperatorAuthored {
			return ov, true, nil
		}
		defID = row.ParentDefID
	}
	return mcpServerOverlay{}, false, nil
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
// "${run.user_bearer}"), read with the same patterns that resolve them. The
// stored-credential syntaxes are read from the value as written AND as the
// request builder writes it when the run carries no ${run.*} credential
// (mcphttp.ExpandRunFallbacks): the builder resolves them in its own output,
// so a name a fallback supplies is sent though the text never spells it.
func credentialRefNames(v string) []string {
	var out []string
	for _, s := range []string{v, mcphttp.ExpandRunFallbacks(v)} {
		for _, n := range credential.RefNames(s) {
			out = append(out, "$cred:"+n)
		}
		for _, n := range credential.GHAppRefNames(s) {
			out = append(out, "$ghapp:"+n)
		}
		for _, n := range credential.OAuthRefNames(s) {
			out = append(out, "$oauth:"+n)
		}
	}
	for _, n := range mcphttp.RunRefNames(v) {
		out = append(out, "${run."+n+"}")
	}
	return out
}
