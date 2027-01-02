package http

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/walkaccess"
)

// RecordWalkOpened writes the audit record of one read of what was said in a
// run somebody else started, made under an `open walk:` rule (RFC JQ). what
// names the read: run, transcript, stream or steps (one page of them). A list
// row and an event of the walk stream stay without content and are not
// recorded. An error means that the content must not be served.
func (s *Server) RecordWalkOpened(ctx context.Context, run store.Run, what string) error {
	if s.tokenAudit == nil {
		return nil
	}
	p, _ := auth.PrincipalFromContext(ctx)
	if err := s.tokenAudit.Record(audit.Event{
		Action: "walk_opened", ActorTenant: p.TenantID, ActorSubject: p.Subject, ActorTokenSuffix: p.TokenSuffix,
		TargetTenant: run.TenantID, TargetSubject: run.UserID, TargetName: "run:" + run.ID,
		AclAction: what, Transport: authz.TransportFrom(ctx),
	}); err != nil {
		slog.ErrorContext(ctx, "walk access: the audit record of a read failed; the read is refused", "run_id", run.ID, "read", what, "err", err)
		return connector.ErrAuditUnavailable
	}
	return nil
}

// writeWalkOpenUnrecorded is the HTTP answer to connector.ErrAuditUnavailable.
func writeWalkOpenUnrecorded(w http.ResponseWriter) {
	writeJSONError(w, http.StatusServiceUnavailable, "audit_unavailable", connector.ErrAuditUnavailable.Error())
}

// openedRunVisitor is visit for a reader of a run somebody else started: the
// prompt the run was built with is left out.
func openedRunVisitor(view walkaccess.View, visit connector.RunEventVisitor) connector.RunEventVisitor {
	if view == walkaccess.Full {
		return visit
	}
	return func(ev providers.Event) error {
		if walkaccess.HoldsPrompt(string(ev.Type)) {
			return nil
		}
		return visit(ev)
	}
}
