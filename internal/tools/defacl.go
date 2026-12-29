package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// RFC EZ §1.2 — a definition write asks its own verb of the definition it
// names. Every `_<family>def` route and RPC carries the op in its body, so
// the transport gates can only ask the family's weakest verb (`read
// def:<fam>/*`); the tool, which every transport and every in-run call
// reaches, asks the op's question here. Without it no ACL could stop a
// definition write.

// DefOpAction is the verb op asks of the definition it names: read for the
// ops that only look, retire for the ones that take a definition out of
// service, and author for every other op — fail closed, so an op added to a
// tool later is asked author even if nobody adds it here. "" for an op that
// names no definition: a team walk's run, poll and cancel, which are walk
// operations, asked of the team by AuthorizeTeamOp.
func DefOpAction(family, op string) string {
	switch op {
	case "get", "list", "verify", "render_diagram":
		return "read"
	case "retire", "delete", "purge":
		return "retire"
	case "run", "poll", "cancel":
		if family == "team" {
			return ""
		}
	}
	return "author"
}

// TeamOpAction is the verb a team walk op asks of the team it acts on (RFC
// EZ §1.2: `run|read|cancel team:<name>`): run to start a walk, read to poll
// one, cancel to end one. "" for every other op — those are definition ops,
// asked by DefOpAction of def:team/<name>.
func TeamOpAction(op string) string {
	switch op {
	case "run":
		return "run"
	case "poll":
		return "read"
	case "cancel":
		return "cancel"
	}
	return ""
}

// AuthorizeTeamOp asks op's verb (TeamOpAction) of team:<name> for each name,
// and of team:* when a name is "" or none is given, judged and recorded as
// AuthorizeDefOp judges a definition op. It returns the refusal and true, or
// a zero Result and false when the op may proceed.
func AuthorizeTeamOp(ctx context.Context, op string, names ...string) (Result, bool) {
	action := TeamOpAction(op)
	if action == "" {
		return Result{}, false
	}
	return authorizeInstances(ctx, action, "team", "", names)
}

// TokenOpAction is the verb a token op asks of the tokens it acts on: mint
// to issue a secret (create, rotate), manage to retire one, read to look.
// "" for an op the tool does not have, which it refuses itself.
func TokenOpAction(op string) string {
	switch op {
	case "create", "rotate":
		return "mint"
	case "retire":
		return "manage"
	case "get", "list":
		return "read"
	}
	return ""
}

// TenantScrapeTokens is the principal:token instance a tenant operator's
// scrape-token ops are asked of; an admin's token ops are asked of every
// token (principal:token:*).
const TenantScrapeTokens = "metrics"

// AuthorizeTokenOp asks op's verb (TokenOpAction) of principal:token:<kind>,
// judged and recorded as AuthorizeDefOp judges a definition op. The route
// gates ask only `read principal:token:*`, the weakest verb, because every op
// travels in one request body. It returns the refusal and true, or a zero
// Result and false when the op may proceed.
func AuthorizeTokenOp(ctx context.Context, op, kind string) (Result, bool) {
	action := TokenOpAction(op)
	if action == "" {
		return Result{}, false
	}
	return authorizeInstances(ctx, action, "principal", "token:", []string{kind})
}

// ACLRecordFunc records a refusal or a shadow divergence of a question a
// tool asked: the audit sink of the surface that stamped it.
type ACLRecordFunc func(ctx context.Context, event string, s authz.Surface, d authz.Decision)

type ctxKeyACLRecorder struct{}

// WithACLRecorder stamps the recorder a tool's ACL question reports to.
func WithACLRecorder(ctx context.Context, fn ACLRecordFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyACLRecorder{}, fn)
}

// defOpSet is the compiled set a definition op is judged by, and whether
// there is anyone to judge. Inside a run it is the run's own (RunPolicy.ACL —
// the originating principal's, inherited by every hop), whatever principal
// the ctx also carries; nil there is decided by the mode (enforce refuses).
// Off a run it is the calling principal's; no principal is open mode or the
// stdio MCP launcher — the operator — and nothing is asked, as the acldef
// operations do.
func defOpSet(ctx context.Context) (*authz.Effective, bool) {
	if RunID(ctx) != "" {
		return PolicyOf(ctx).ACL, true
	}
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return nil, false
	}
	return p.Effective, true
}

// AuthorizeDefOp asks op's verb (DefOpAction) of def:<family>/<name> for
// each name, and of def:<family>/* when a name is "" or none is given — a
// definition the caller could not name is judged by the family-wide
// question, which only a rule covering the whole family answers. It
// returns the refusal and true, or a zero Result and false when the op may
// proceed.
func AuthorizeDefOp(ctx context.Context, family, op string, names ...string) (Result, bool) {
	action := DefOpAction(family, op)
	if action == "" {
		return Result{}, false
	}
	return authorizeInstances(ctx, action, "def", family+"/", names)
}

// authorizeInstances asks action of typ:<prefix><name> for each name, and of
// typ:<prefix>* for a name that is "" or when none is given, against the set
// defOpSet picks. It returns the first refusal and true, or a zero Result and
// false when every question is admitted.
func authorizeInstances(ctx context.Context, action, typ, prefix string, names []string) (Result, bool) {
	eff, judged := defOpSet(ctx)
	if !judged {
		return Result{}, false
	}
	if len(names) == 0 {
		names = []string{""}
	}
	asked := map[string]bool{}
	for _, name := range names {
		if name == "" {
			name = "*"
		}
		if asked[name] {
			continue
		}
		asked[name] = true
		surface := authz.Surface{Action: action, Type: typ, Name: prefix + name}
		if r, refused := judgeDefOp(ctx, eff, surface); refused {
			return r, true
		}
	}
	return Result{}, false
}

// aclRefusal is the refusal body, field for field the one the HTTP gate
// writes, so every surface carries one code: acl_denied, or acl_unavailable
// when enforce mode had no set to decide with.
type aclRefusal struct {
	Code     string         `json:"code"`
	Error    string         `json:"error"`
	Action   string         `json:"action,omitempty"`
	Resource string         `json:"resource,omitempty"`
	Reasons  []authz.Reason `json:"reasons,omitempty"`
}

func judgeDefOp(ctx context.Context, eff *authz.Effective, s authz.Surface) (Result, bool) {
	res := authz.EvaluateSurface(ctx, eff, s, true)
	switch {
	case res.Unavailable:
		recordDefOp(ctx, eff, "acl_unavailable", s, res.Decision)
		msg := "access control could not be evaluated; retry"
		return aclRefusalResult(aclRefusal{Code: "acl_unavailable", Error: msg},
			&ErrorInfo{Category: CategoryTransient, Retryable: true, Description: msg}), true
	case res.Diverged:
		recordDefOp(ctx, eff, "acl_shadow_diverged", s, res.Decision)
	case !res.Allowed:
		recordDefOp(ctx, eff, "acl_denied", s, res.Decision)
		msg := aclDeniedText(s, res.Decision)
		return aclRefusalResult(aclRefusal{Code: "acl_denied", Error: msg, Action: s.Action, Resource: s.Type + ":" + s.Name, Reasons: res.Decision.Reasons},
			&ErrorInfo{Category: CategoryPermission, Description: msg}), true
	}
	return Result{}, false
}

// CodeAuthoringRestricted is the code of a definition write refused because its
// caller may not store new or changed code (RFC JF 4.7), and the audit event it
// is recorded as. Not an access-control answer: no rule can grant it.
const CodeAuthoringRestricted = "code_authoring_restricted"

// CodeAuthoringRefused is the result of that refusal, recorded as a refusal of
// AuthorizeDefOp is.
func CodeAuthoringRefused(ctx context.Context, family, name, msg string) Result {
	eff, _ := defOpSet(ctx)
	s := authz.Surface{Action: "author", Type: "def", Name: family + "/" + name}
	recordDefOp(ctx, eff, CodeAuthoringRestricted, s, authz.Decision{Outcome: authz.Denied})
	return aclRefusalResult(aclRefusal{Code: CodeAuthoringRestricted, Error: msg, Action: s.Action, Resource: s.Type + ":" + s.Name},
		&ErrorInfo{Category: CategoryPermission, Description: msg})
}

// ACLRefusalCode reports whether a failed result is a refusal of
// AuthorizeDefOp, AuthorizeTeamOp or CodeAuthoringRefused, and its code:
// acl_denied, acl_unavailable or code_authoring_restricted. A transport that
// answers in status codes (HTTP) answers it as the route gate does.
func ACLRefusalCode(text string, info *ErrorInfo) (string, bool) {
	if info == nil || (info.Category != CategoryPermission && info.Category != CategoryTransient) {
		return "", false
	}
	var b aclRefusal
	if json.Unmarshal([]byte(text), &b) != nil {
		return "", false
	}
	switch b.Code {
	case "acl_denied", "acl_unavailable", CodeAuthoringRestricted:
		return b.Code, true
	}
	return "", false
}

func aclRefusalResult(body aclRefusal, info *ErrorInfo) Result {
	text, err := json.Marshal(body)
	if err != nil {
		text = []byte(body.Error)
	}
	return Result{Text: string(text), IsError: true, Error: info}
}

// aclDeniedText is the HTTP gate's wording of a refusal.
func aclDeniedText(s authz.Surface, d authz.Decision) string {
	if d.Outcome == authz.Denied && len(d.Reasons) > 0 {
		return fmt.Sprintf("%s %s:%s is denied by %s rule %d", s.Action, s.Type, s.Name, d.Reasons[0].ACL, d.Reasons[0].RuleIndex)
	}
	return fmt.Sprintf("no rule allows %s %s:%s", s.Action, s.Type, s.Name)
}

// recordDefOp reports to the stamped recorder, or logs when none is (a run
// started where no recorder was stamped). Names and ids only.
func recordDefOp(ctx context.Context, eff *authz.Effective, event string, s authz.Surface, d authz.Decision) {
	if fn, ok := ctx.Value(ctxKeyACLRecorder{}).(ACLRecordFunc); ok {
		fn(ctx, event, s, d)
		return
	}
	var tenant, subject string
	if eff != nil {
		tenant, subject = eff.Subject.TenantID, eff.Subject.ID
	}
	_, app := AppCallOf(ctx)
	slog.Warn("authz: "+event, "tenant", tenant, "subject", subject, "action", s.Action,
		"resource", s.Type+":"+s.Name, "outcome", d.Outcome.String(), "app", app)
}

// AuditUnavailablePrefix starts the text of a tool result refusing a change
// because its audit record could not be written. A transport that answers in
// status codes (HTTP) answers it 503, and shows the caller the rest of the
// text: it names the op and what was or was not done, nothing else.
const AuditUnavailablePrefix = "audit_unavailable:"

// AuditUnavailable is the tool result refusing a change for its audit
// record: transient, since the audit store may answer on a retry.
func AuditUnavailable(op string) Result {
	return Result{IsError: true,
		Text: AuditUnavailablePrefix + " " + op + ": the audit record of this change could not be written, so the change was not made",
		Error: &ErrorInfo{Category: CategoryTransient, Retryable: true,
			Description: "The audit store could not record this change, so it was not made. Retry later; an operator should check the audit store."}}
}
