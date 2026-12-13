package snapshot

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/credential"
)

// RFC ID part B: a credential placed for a user or an agent is an ordinary
// secret, and credential_defs carries no ordinary secret (RFC GB): its value
// is sealed under this deployment's key. So a placement, its value, its name
// and its placed_by never reach an envelope, and a round trip through capture
// and restore succeeds with it present and restores nothing of it.
func TestSnapshotCredentialPlaced_RoundTripCarriesNoPlacement(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	sealer, err := credential.NewSealer(base64.StdEncoding.EncodeToString(make([]byte, 32)), "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	urls := []string{"https://forge.example/acme"}
	for _, id := range []credential.Identity{
		{TenantID: "acme", Scope: "user", ScopeID: "alice", Name: "placed-user-cred"},
		{TenantID: "acme", Scope: "agent", ScopeID: "orchestrator", Name: "placed-agent-cred"},
	} {
		if _, err := credential.NewEngine(src, sealer).PlaceInline(ctx, id, "placed-secret-value", nil, &urls, nil, "placer-subject"); err != nil {
			t.Fatal(err)
		}
	}
	env := mustCapture(t, src)
	for _, s := range []string{"placed-secret-value", "placed-user-cred", "placed-agent-cred", "placer-subject"} {
		if strings.Contains(string(env), s) {
			t.Errorf("the envelope carries %q", s)
		}
	}
	mustRestore(t, dst, env, RestoreOptions{Validators: passValidators()})
	rows, err := dst.CredentialDefListAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("restore brought back %d credential rows: %+v", len(rows), rows)
	}
}
