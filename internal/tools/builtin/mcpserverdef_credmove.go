package builtin

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// memberForkCredentialMoveGuard refuses a member's MCPServerDef fork that
// changes where the server's requests go while the fork still carries
// credential-reference headers it did not write (RFC HP §4, D2).
//
// A $cred:, $oauth: (or $ghapp:) header resolves per request from the RUN's
// identity, and a ${run.*} header from the run's own caller. So a version
// whose url points at the member's host, and which kept the parent's
// reference headers, would have every colleague's run send the colleague's
// own token to that host, wherever the host allowlist admits it. "Did not
// write" is "present unchanged from the parent": removing the header, or
// writing a value of one's own, is allowed, and so is keeping the headers
// with the destination unchanged.
//
// It holds for a fork without promote too: a version the member promotes
// later (a name it holds, or a free one) would carry the same headers. The
// operator plane and runs are not narrowed here, as with memberPromoteGuard.
// The refusal names header keys only, never a value.
func memberForkCredentialMoveGuard(ctx context.Context, def, parent mcpServerOverlay) error {
	if tools.IsOperatorPlane(ctx) || !tools.IsOffRunPlane(ctx) {
		return nil
	}
	if !mcpDestinationChanged(def, parent) {
		return nil
	}
	keys := inheritedCredentialHeaders(def, parent)
	if len(keys) == 0 {
		return nil
	}
	return fmt.Errorf("fork: this fork changes where the server's requests go but keeps the credential header(s) %s from the version it forks, which you did not write; remove them or supply your own values",
		strings.Join(keys, ", "))
}

// mcpDestinationChanged reports whether def sends its requests somewhere other
// than parent: the transport, the url, or for stdio the command and its args.
// Headers, env and the rest change what is sent, not where.
func mcpDestinationChanged(def, parent mcpServerOverlay) bool {
	return def.Transport != parent.Transport || def.URL != parent.URL ||
		def.Command != parent.Command || !slices.Equal(def.Args, parent.Args)
}

// inheritedCredentialHeaders names, sorted, each header of def that carries a
// credential reference with the exact value the parent's header of that key
// had: one the forker inherited rather than wrote.
func inheritedCredentialHeaders(def, parent mcpServerOverlay) []string {
	var out []string
	for k, v := range def.Headers {
		pv, ok := parent.Headers[k]
		if ok && pv == v && carriesCredentialRef(v) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// carriesCredentialRef reports a header value the runtime fills from the
// run's identity at request time: a stored-credential reference of any syntax
// (credential.HasAnyRef), or a ${run.*} reference to the run caller's own
// credentials or bearer.
func carriesCredentialRef(v string) bool {
	return credential.HasAnyRef(v) || strings.Contains(v, "${run.")
}
