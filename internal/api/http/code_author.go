package http

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor/stored"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/snapshot"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// code_author.go — the server's half of who may author code (RFC JF): it
// counts the principals the default depends on, hands the policy to the tools
// that ask it, and reports the code already stored. The gate itself is in
// internal/tools/builtin/code_author.go.

const (
	// codeReportTimeout bounds the report, which reads every definition in
	// force that may hold code, so a slow store never holds up the boot.
	codeReportTimeout = 30 * time.Second
	// codeReportMaxLines bounds the log lines of one report; GET
	// /v1/_code_authoring and `loomcycle doctor` list them all.
	codeReportMaxLines = 20
)

// newCodeAuthors builds the policy over the live config and the store, and
// tells the store when a token it inserts makes a second principal.
func (s *Server) newCodeAuthors() *codeauthor.Policy {
	if s.store != nil {
		s.store.SetCodeAuthoringRule(func(principals, admins int) bool {
			return s.cfg().CodeAuthorCount(principals, admins).Several()
		})
	}
	return codeauthor.NewPolicy(
		func() codeauthor.Value { return s.cfg().CodeAuthoring() },
		func(ctx context.Context) (codeauthor.Count, error) {
			if s.store == nil {
				return s.cfg().CodeAuthorCount(0, 0), nil
			}
			c, err := s.countCodeAuthors(ctx, s.cfg())
			if err != nil {
				return c, err
			}
			c.ClosedBefore, err = s.store.CodeAuthoringClosed(ctx)
			return c, err
		},
		func(ctx context.Context) error {
			if s.store == nil {
				return nil // nothing can be stored, code neither
			}
			return s.store.CodeAuthoringClose(ctx)
		}, slog.Default())
}

// countCodeAuthors counts the principals there would be under cfg. When the
// store cannot count its tokens the answer still holds the configuration's.
func (s *Server) countCodeAuthors(ctx context.Context, cfg *config.Config) (codeauthor.Count, error) {
	principals, err := s.store.OperatorTokenDefCountPrincipals(ctx)
	if err != nil {
		return cfg.CodeAuthorCount(0, 0), err
	}
	admins, err := s.store.OperatorTokenDefCountActiveAdmin(ctx)
	if err != nil {
		return cfg.CodeAuthorCount(principals, 0), err
	}
	return cfg.CodeAuthorCount(principals, admins), nil
}

// closeCodeAuthoringFor records, before a reload changes the principals or the
// gates of the configuration, that there are several under the old one or the
// new one: after the reload nobody could count those it took away.
func (s *Server) closeCodeAuthoringFor(ctx context.Context, prev, next *config.Config) error {
	if s.store == nil || prev.CodeAuthorCount(0, 0) == next.CodeAuthorCount(0, 0) {
		return nil
	}
	for _, cfg := range []*config.Config{prev, next} {
		c, err := s.countCodeAuthors(ctx, cfg)
		if err != nil {
			return err
		}
		if c.Several() {
			return s.store.CodeAuthoringClose(ctx)
		}
	}
	return nil
}

// giveCodeAuthors hands the policy to a tool that asks it. One that has a
// policy already keeps it (a test's).
func (s *Server) giveCodeAuthors(t tools.Tool) {
	switch t := t.(type) {
	case *builtin.AgentDef:
		if t != nil && t.CodeAuthors == nil {
			t.CodeAuthors = s.codeAuthors
		}
	case *builtin.TeamDef:
		// A team's own agents are written through its AgentDef.
		if t != nil && t.Agents != nil {
			s.giveCodeAuthors(t.Agents)
		}
	case *builtin.HookDef:
		if t != nil && t.CodeAuthors == nil {
			t.CodeAuthors = s.codeAuthors
		}
	case *builtin.Context:
		if t != nil && t.CodeAuthors == nil {
			t.CodeAuthors = s.codeAuthors
		}
	}
}

// callerMayAuthorCode reports whether the request's caller could store new
// code, asked of the ctx its definition call would run under. A count that
// failed is a no, as the write would be refused.
func (s *Server) callerMayAuthorCode(ctx context.Context) bool {
	may, _, err := builtin.MayAuthorCode(substrateAdminCtx(ctx), s.codeAuthors)
	return err == nil && may
}

// storedCode is the report of what is stored, for the value in effect.
func (s *Server) storedCode(ctx context.Context) (codeauthor.Decision, stored.Report, error) {
	ctx, cancel := context.WithTimeout(ctx, codeReportTimeout)
	defer cancel()
	d, err := s.codeAuthors.Describe(ctx)
	if err != nil {
		return d, stored.Report{}, err
	}
	if s.store == nil {
		return d, stored.Report{Unvouched: []stored.Def{}}, nil
	}
	rep, err := stored.Read(ctx, s.store, d.Value)
	return d, rep, err
}

// ReportStoredCode logs the value in effect and every definition in force
// whose code no operator is known to have stored (RFC JF 5.2). Run at boot and
// after a snapshot restore; it never fails either. Names only, never code.
func (s *Server) ReportStoredCode(ctx context.Context) stored.Report {
	_, rep, err := s.storedCode(ctx)
	if err != nil {
		slog.WarnContext(ctx, "code authoring: could not report the stored code", "err", err)
		return rep
	}
	if len(rep.Unvouched) == 0 {
		return rep
	}
	slog.WarnContext(ctx, "code authoring: definitions in force hold code no operator is known to have stored; they keep running. "+
		"Read each one, then retire it or save it again as the operator",
		"count", len(rep.Unvouched), "code_definitions", rep.Total)
	for i, d := range rep.Unvouched {
		if i == codeReportMaxLines {
			slog.WarnContext(ctx, "code authoring: more such definitions exist; `loomcycle doctor` and GET /v1/_code_authoring list them all",
				"not_shown", len(rep.Unvouched)-i)
			break
		}
		slog.WarnContext(ctx, "code authoring: stored code to check", "tenant", d.TenantID, "family", d.Family,
			"name", d.Name, "version", d.Version, "author", d.Author)
	}
	return rep
}

// reportRestoredCode adds to a restore's result what the instance holds after
// it: a snapshot brings code in without asking the gate, so whoever restored it
// is told.
func (s *Server) reportRestoredCode(ctx context.Context, result *snapshot.RestoreResult) {
	rep := s.ReportStoredCode(ctx)
	result.CodeDefs = rep.Total
	result.CodeDefsUnvouched = rep.Unvouched
	if len(rep.Unvouched) == 0 {
		return
	}
	var names []string
	for _, d := range rep.Unvouched[:min(len(rep.Unvouched), codeReportMaxLines)] {
		names = append(names, fmt.Sprintf("%q %s %q v%d (%s)", d.TenantID, d.Family, d.Name, d.Version, d.Author))
	}
	result.Warnings = append(result.Warnings, fmt.Sprintf(
		"%d definitions in force hold code no operator is known to have stored. Read each one, then retire it or save it again: %s",
		len(rep.Unvouched), strings.Join(names, "; ")))
}

// codeAuthoringResponse is GET /v1/_code_authoring: the value in effect, why,
// and the stored code to check. For the deployment's operator only: it says
// how many principals exist and names definitions of every tenant.
type codeAuthoringResponse struct {
	Value      codeauthor.Value `json:"value"`
	Explicit   bool             `json:"explicit"`
	Reason     string           `json:"reason"`
	Principals int              `json:"principals"`
	SignInGate bool             `json:"sign_in_gate"`
	// OpenForSeveral: opened by the setting while more than one principal
	// exists.
	OpenForSeveral bool          `json:"open_for_several"`
	Definitions    stored.Report `json:"definitions"`
}

func (s *Server) handleCodeAuthoring(w http.ResponseWriter, r *http.Request) {
	// The route table asks substrate:admin; asked again here, as a mistake
	// there would show one tenant's definition names to another.
	if p, ok := auth.PrincipalFromContext(r.Context()); ok && !p.Legacy && !auth.HasScope(p.Scopes, auth.ScopeAdmin) {
		writeJSONError(w, http.StatusForbidden, "forbidden", "code authoring is shown to the operator of the deployment")
		return
	}
	d, rep, err := s.storedCode(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "code authoring: report failed", "err", err)
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable", "could not read who may author code and what is stored; retry")
		return
	}
	writeJSONOK(w, codeAuthoringResponse{Value: d.Value, Explicit: d.Explicit, Reason: d.Reason(),
		Principals: d.Count.Principals, SignInGate: d.Count.Gate, OpenForSeveral: d.OpenedForSeveral(), Definitions: rep})
}

// codeAuthorRoutes registers the report of who may store code. Admin only (the
// route table, authz.HTTPRoute).
func (s *Server) codeAuthorRoutes(mux *http.ServeMux) *http.ServeMux {
	mux.Handle("GET /v1/_code_authoring", recoveryMiddleware(s.authMiddleware(http.HandlerFunc(s.handleCodeAuthoring))))
	return mux
}
