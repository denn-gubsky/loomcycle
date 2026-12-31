// identitydocs.go — provisioning the tenant's own Document at the moment a principal of
// the tenant is ESTABLISHED, rather than on the first run that happens to reference it.
package http

import (
	"context"
	"log/slog"
)

// ProvisionTenantDoc creates tenant's root Document if it does not exist yet.
//
// WHY EAGER, WHEN LAZY ALREADY WORKS. The document is a template an operator is expected
// to fill in, and a document that appears only when an agent asks for it cannot be found
// by the person meant to fill it in. A principal coming into existence (a user, a token,
// a declared principal at boot) is when the tenant does, and it is rare, so the
// exists-check is off every hot path.
//
// THE USER'S PROFILE IS NOT CREATED HERE (RFC JM §2). It gives each user a SQL Memory
// scope of their own: on postgres two schemas, two login roles and some forty tables per
// user who never edits it. Readers are served its template until the first save
// (builtin's document_user_root.go), and the Web UI's Documents page offers it for
// editing, so it can be found all the same.
//
// BEST-EFFORT, ALWAYS. A failure here must never fail the thing that triggered it. The
// ensure* helper is idempotent, singleflighted in-process and advisory-locked across
// replicas, so a skipped or failed pass is recovered by the next one, or by the first run
// that references the document.
func (s *Server) ProvisionTenantDoc(ctx context.Context, tenant string) {
	if s.store == nil || s.sqlMem == nil {
		return // no SQL Memory: Documents are unavailable, and that is not an error here
	}
	// Nil means a Server assembled without a config — a test, or a degraded
	// construction. Writing to the operator's data without knowing the configuration is
	// worse than skipping it.
	if s.cfg() == nil {
		return
	}
	s.ensureTenantRootDoc(ctx, memInject{Tenant: tenant})
}

// ProvisionDeclaredPrincipalDocs provisions the root Document of every tenant a
// config-declared principal belongs to, at boot: such a tenant is established before
// anybody has authenticated.
//
// Runs to completion synchronously against however many principals the config declares —
// a hand-written list, so tens at most. The caller decides whether to background it.
func (s *Server) ProvisionDeclaredPrincipalDocs(ctx context.Context) {
	if s.store == nil || s.sqlMem == nil {
		return
	}
	cfg := s.cfg()
	if cfg == nil {
		return
	}
	seen := map[string]bool{}
	for _, dp := range cfg.ResolvedPrincipals {
		t := dp.Principal.TenantID
		if seen[t] {
			continue
		}
		seen[t] = true
		s.ProvisionTenantDoc(ctx, t)
	}
	if len(seen) > 0 {
		slog.Info("memory: provisioned the tenant document for declared principals", "tenants", len(seen))
	}
}
