package http

// erasure_report.go — the HTTP face of GET /v1/_erasure.
//
// The logic lives in internal/erasure so MCP, gRPC and the adapters run the SAME
// code. What stays here is the one thing a transport genuinely owns: deciding
// WHICH tenant this caller may act in. That is an auth decision and cannot be
// pushed down — the service takes an already-resolved tenant and never guesses.

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// erasureService builds the shared service from this server's stores. Every
// transport reaches erasure through here (MCP and gRPC via the connector
// methods below), so the access-control hooks are wired once for all of them.
func (s *Server) erasureService() *erasure.Service {
	svc := &erasure.Service{
		Store: s.store, SqlMem: s.sqlMem,
		ACLStatic: func() *authz.Static {
			if c := s.cfg(); c != nil {
				return c.ResolvedACL
			}
			return nil
		},
		// The same epilogue as an ACL management write: invalidate the cached
		// sets on every replica and record the change in the ACL audit trail.
		ACLChanged: func(ctx context.Context, tenant, subject string) {
			s.aclChanged(ctx, tenant, "subject_access_erased", subject)
		},
		// The subject's member tokens, by the rule user delete/disable use;
		// retiring flushes the auth cache on every replica, and each retire is
		// recorded as a token retire would be.
		ListTokens: s.erasureSubjectTokens,
		// The subject's app sign-ins and their access tokens, ended before
		// the account's rows go (endSubjectAppSignIns says why first).
		EndAppSignIns: func(ctx context.Context, tenant, subject string) error {
			_, err := s.endSubjectCredentialsOf(ctx, tenant, subject, teardownErasure, credAppSignIns)
			return err
		},
		// Config-declared principals of the subject, by name (never the
		// secret): an erasure cannot edit the config, so it names them.
		DeclaredPrincipals: func(tenant, subject string) []string {
			var names []string
			if c := s.cfg(); c != nil {
				for _, d := range c.ResolvedPrincipals {
					if d.Principal.TenantID == tenant && d.Principal.Subject == subject {
						names = append(names, strings.TrimPrefix(d.Principal.TokenDefID, "cfg:"))
					}
				}
			}
			return names
		},
		// The erasure deletes the sessions with the account (UserErase), so
		// only the tokens are ended here.
		RetireTokens: func(ctx context.Context, tenant, subject string) ([]store.OperatorTokenDefRow, error) {
			return s.endSubjectCredentialsOf(ctx, tenant, subject, teardownErasure, credDelegatedTokens|credPersonalWorkerTokens)
		},
	}
	// The subject's user workspace templates' archives (RFC GW D-P6-38).
	if c := s.cfg(); c != nil {
		dir := c.WorkspaceTemplateDir()
		svc.TemplateArchive = func(id string) (string, error) { return lifecycle.TemplateArchivePath(dir, id) }
	}
	// A durable workspace goes with its user's erasure (RFC GW P12 Q2).
	if s.workspaces != nil {
		svc.EraseDurableWorkspaces = s.workspaces.EraseDurable
	}
	// The subject's pages close once the account's tombstone and deletion
	// mark are written (RFC IH §6.13.5), whatever durable workspaces it has.
	if s.exposures != nil {
		if c, ok := s.exposures.x.(erasedSurfaceCloser); ok {
			svc.CloseUserPages = c.CloseErasedUserSurfaces
		}
	}
	// The subject's live runs end with its account (owner ruling 2026-12-17).
	svc.CancelRuns = func(ctx context.Context, tenant, subject string, dryRun bool) (int, error) {
		if dryRun {
			return s.countRemovedOwnerRuns(ctx, tenant, subject)
		}
		return s.cancelRemovedOwnerRuns(ctx, tenant, subject, reasonOwnerErased)
	}
	s.wireErasureSubjects(svc)
	return svc
}

// resolveErasureTenant applies the tenant rule both erasure routes share.
//
// An admin with no ?tenant= means "all tenants" everywhere else in this API, and
// here that cannot be served: a subject id is only meaningful WITHIN a tenant —
// the same string in two tenants is two different people. Refusing rather than
// defaulting, because the default is the trap: `all` carries tenant "", which
// every store read would interpret as the DEFAULT tenant and answer confidently
// about the wrong people. On the write path it would DELETE them.
//
// Has() rather than != "": it distinguishes an explicit `?tenant=` (the default
// tenant, i.e. the whole deployment on a single-tenant install) from an omitted
// one. Without that, a single-tenant admin could not ask at all.
func (s *Server) resolveErasureTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	tenant, all := s.principalTenantScope(r.Context(), r.URL.Query().Get("tenant"))
	if all && !r.URL.Query().Has("tenant") {
		writeJSONError(w, http.StatusBadRequest, "tenant_required",
			"an admin token must name the tenant: a subject id is only unique within one. "+
				"Pass ?tenant=<id>, or ?tenant= for the default tenant.")
		return "", false
	}
	return tenant, true
}

// handleErasureReport serves GET /v1/_erasure?subject=…
//
// Gated ScopeTenant: answering a data-subject request is the tenant operator's
// job, and it aggregates a view this principal can already reach rather than
// granting new reach.
func (s *Server) handleErasureReport(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "no_store", "no store configured")
		return
	}
	tenant, ok := s.resolveErasureTenant(w, r)
	if !ok {
		return
	}
	rep, err := s.erasureService().Report(r.Context(), tenant, r.URL.Query().Get("subject"))
	if errors.Is(err, erasure.ErrNoSubject) {
		writeJSONError(w, http.StatusBadRequest, "missing_subject",
			"pass ?subject=<user id> — the principal whose footprint to report")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "erasure_report_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// ErasureReport implements connector.Connector, so MCP and gRPC run the same
// code the HTTP route does. The tenant arrives resolved — the transport that
// called in owns that decision.
func (s *Server) ErasureReport(ctx context.Context, tenant, subject string) (erasure.Report, error) {
	if s.store == nil {
		return erasure.Report{}, errors.New("no store configured")
	}
	return s.erasureService().Report(ctx, tenant, subject)
}
