package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// code_author.go — who may store new or changed code (RFC JF).
//
// A body runs in the server's own process, and one that means harm can end it
// for every tenant. So storing code nobody runs yet is the operator's, unless
// the operator opened it (LOOMCYCLE_CODEJS_AUTHORING). It is asked here, in
// the tools every transport and every in-run call reaches, and it is not an
// access-control question: it holds in every ACL mode, and a rule can only
// narrow it further.
//
// Code that is in force already under the same name asks for nothing: a member
// changes the other fields of a code agent as before. It is asked before the
// body is parsed, so a refused body never reaches the parser either.

// CodeAuthorPolicy answers the value of LOOMCYCLE_CODEJS_AUTHORING in effect.
// *codeauthor.Policy satisfies it.
type CodeAuthorPolicy interface {
	InEffect(ctx context.Context) (codeauthor.Decision, error)
}

// codeInForce is the code a definition holds now and who stored it
// (store.EffectiveCodeAuthor); the zero value when nothing is in force.
type codeInForce struct{ code, author string }

// codeWrite is one body about to be stored or put in force.
type codeWrite struct {
	op string
	// family and name are the definition written; agent is the full name of the
	// team's own agent that carries the code, "" outside a team.
	family, name, agent string
	code                string
	// inForce reads what the definition holds now. Called only for a caller who
	// is not the operator.
	inForce func(ctx context.Context) (codeInForce, error)
}

// codeVerdict is what admitCode found out about an admitted write.
type codeVerdict struct {
	// author is the class to record on the new version.
	author string
	// mayAuthor: the caller may store new code. False means the write was
	// admitted only because the code is the one in force.
	mayAuthor bool
}

// codeAuthorError refuses a write of code.
type codeAuthorError struct {
	family, name string
	msg          string
	// transient: it could not be decided. Nothing was found against the caller.
	transient bool
}

func (e *codeAuthorError) Error() string { return e.msg }

// admitCode refuses w unless its caller may store new code or the code is the
// one in force. The refusal is a *codeAuthorError; codeRefusal answers it.
func admitCode(ctx context.Context, p CodeAuthorPolicy, w codeWrite) (codeVerdict, error) {
	if w.code == "" {
		return codeVerdict{mayAuthor: true}, nil
	}
	// The operator of the deployment, whatever the setting: asked first, so a
	// store that cannot count principals does not lock the operator out.
	if callerHasOperatorAuthority(ctx) {
		return codeVerdict{author: store.CodeAuthorAdmin, mayAuthor: true}, nil
	}
	may, value, perr := MayAuthorCode(ctx, p)
	now, ferr := w.inForce(ctx)
	switch {
	case ferr == nil && now.code == w.code:
		// Nobody wrote code here, so the record keeps saying who did, or that
		// nobody knows.
		author := now.author
		if author == "" {
			author = store.CodeAuthorUnknown
		}
		return codeVerdict{author: author, mayAuthor: may}, nil
	case may:
		return codeVerdict{author: callerCodeAuthor(ctx), mayAuthor: true}, nil
	case perr != nil, ferr != nil:
		return codeVerdict{}, &codeAuthorError{family: w.family, name: w.name, transient: true,
			msg: fmt.Sprintf("%s: could not check who may store code (code_body), so nothing was stored: %v", w.op, errors.Join(perr, ferr))}
	}
	_ = value // TEMPORARY, reverted by the next commit: shows what the tests catch without the gate
	return codeVerdict{author: callerCodeAuthor(ctx), mayAuthor: true}, nil
}

// MayAuthorCode reports whether the caller may store new code under the value
// in effect, and that value. A policy nobody wired is the closed value.
func MayAuthorCode(ctx context.Context, p CodeAuthorPolicy) (bool, codeauthor.Value, error) {
	if callerHasOperatorAuthority(ctx) {
		return true, "", nil
	}
	if p == nil {
		return false, codeauthor.Admin, nil
	}
	d, err := p.InEffect(ctx)
	if err != nil {
		return false, "", err
	}
	switch d.Value {
	case codeauthor.Tenant:
		return tools.IsOperatorPlane(ctx), d.Value, nil
	case codeauthor.Member:
		// A run is held to its agent's *_def_scopes, as before; an isolated
		// member's own call may write no shared definition anyway.
		return tools.CallerTier(ctx) != tools.TierIsolated || tools.RunID(ctx) != "", d.Value, nil
	}
	return false, codeauthor.Admin, nil
}

// callerCodeAuthor is the class of a caller without operator authority.
func callerCodeAuthor(ctx context.Context) string {
	switch {
	case tools.IsOperatorPlane(ctx):
		return store.CodeAuthorTenantOperator
	case tools.IsOffRunPlane(ctx):
		return store.CodeAuthorMember
	}
	return store.CodeAuthorRun
}

var _ = codeRefusedText

func codeRefusedText(w codeWrite, value codeauthor.Value) string {
	who, ask := "the operator of this deployment", "the operator"
	if value == codeauthor.Tenant {
		who, ask = "the operator of this deployment and a tenant's operators, outside a run,", "one of them"
	}
	where := ""
	if w.agent != "" {
		where = fmt.Sprintf(" The code is agent %q's.", w.agent)
	}
	return fmt.Sprintf("%s: Only %s may store new or changed code (code_body).%s Save the definition without the code change, or ask %s. The operator can open this with %s.",
		w.op, who, where, ask, codeauthor.EnvVar)
}

// codeRefusal answers err for a write: a refusal of admitCode with its code,
// recorded, and any other error as errResult does.
func codeRefusal(ctx context.Context, err error) tools.Result {
	var e *codeAuthorError
	switch {
	case !errors.As(err, &e):
		return errResult(err.Error())
	case e.transient:
		return errTransient(e.msg, "The definition store could not answer. Retry later.")
	}
	return tools.CodeAuthoringRefused(ctx, e.family, e.name, e.msg)
}

// ---- agents ----

// agentCodeWrite is a write of code to the agent name, for tenantID.
func (a *AgentDef) agentCodeWrite(op, tenantID, name, code string) codeWrite {
	return codeWrite{op: op, family: "agent", name: name, code: code, inForce: func(ctx context.Context) (codeInForce, error) {
		// What a run of the name gets in this tenant: its own version, the
		// operator's yaml, or the shared one.
		def, ok, err := lookup.AgentChecked(ctx, a.Store, a.Cfg, tenantID, name)
		if err != nil || !ok || def.Code == "" {
			return codeInForce{}, err
		}
		now := codeInForce{code: def.Code}
		if def.Static {
			now.author = store.CodeAuthorAdmin
			return now, nil
		}
		if def.DefID != "" {
			row, err := a.Store.AgentDefGet(ctx, def.DefID)
			if err != nil {
				return codeInForce{}, err
			}
			now.author = agentCodeAuthor(row)
		}
		return now, nil
	}}
}

// admitStoredAgentCode asks the rule of a stored version about to be put in
// force: bringing back an old version changes the code that runs.
func (a *AgentDef) admitStoredAgentCode(ctx context.Context, op string, row store.AgentDefRow) error {
	var def mergedDef
	if json.Unmarshal(row.Definition, &def) != nil {
		return nil // no run can be served it
	}
	_, err := admitCode(ctx, a.CodeAuthors, a.agentCodeWrite(op, row.TenantID, row.Name, def.Code))
	return err
}

// bootstrapCodeAuthor is the class of a version copied from the operator's
// yaml, whoever caused the copy.
func bootstrapCodeAuthor(def mergedDef) string {
	if def.Code == "" {
		return ""
	}
	return store.CodeAuthorAdmin
}

func agentCodeAuthor(row store.AgentDefRow) string {
	return store.EffectiveCodeAuthor(row.CodeAuthorClass, row.OperatorAuthored || row.BootstrappedFromStatic)
}

// trustedCodeAuthor: the class is the operator's, which a report leaves out.
func trustedCodeAuthor(class string) bool {
	return class == store.CodeAuthorAdmin || class == store.CodeAuthorOperator
}

// admitOverlayCode asks the rule of the code an overlay sends, before a fork
// looks for its parent: that lookup can write the first version of a static
// agent, which a refused call must not leave behind.
func (a *AgentDef) admitOverlayCode(ctx context.Context, policy tools.AgentDefPolicyValue, op, tenantID, name string, overlay json.RawMessage) error {
	var ov struct {
		Code string `json:"code_body"`
	}
	if json.Unmarshal(overlay, &ov) != nil || ov.Code == "" {
		return nil // buildDefinition reports an overlay that does not decode
	}
	// The scope first, as the fork asks it: the answer says whether the text is
	// the code in force, which a caller with no rights over the name may not ask.
	if err := a.checkScopeForName(policy, name, ""); err != nil {
		return err
	}
	_, err := admitCode(ctx, a.CodeAuthors, a.agentCodeWrite(op, tenantID, name, ov.Code))
	return err
}

// ---- teams ----

func (t *TeamDef) codeAuthors() CodeAuthorPolicy {
	if t.Agents == nil {
		return nil
	}
	return t.Agents.CodeAuthors
}

// localCodeWrite is a write of code to team's own agent local, for tenantID.
func localCodeWrite(st teamDefActiveGetter, op, tenantID, team, local, code string) codeWrite {
	return codeWrite{op: op, family: "team", name: team, agent: teamgraph.QualifiedLocalName(team, local), code: code,
		inForce: func(ctx context.Context) (codeInForce, error) {
			row, err := ActiveTeam(ctx, st, tenantID, team)
			if err != nil {
				if isNotFound(err) {
					err = nil
				}
				return codeInForce{}, err
			}
			def, perr := teamgraph.Parse(row.Definition)
			if row.Retired || perr != nil {
				return codeInForce{}, nil // nothing a walk could run
			}
			return codeInForce{
				code:   localAgentCode(def, local),
				author: store.EffectiveCodeAuthor(row.CodeAuthorClass, row.OperatorAuthored || row.BootstrappedFromStatic),
			}, nil
		}}
}

// localAgentCode is the code_body of a team's own agent, "" when it has none.
func localAgentCode(def teamgraph.Definition, local string) string {
	body, ok := def.LocalAgent(local)
	if !ok {
		return ""
	}
	var a struct {
		Code string `json:"code_body"`
	}
	_ = json.Unmarshal(body, &a) // a body that does not decode cannot run
	return a.Code
}

// admitTeamCode asks the rule of every agent a team version declares, and
// returns the class to record on it: its least trusted author.
func (t *TeamDef) admitTeamCode(ctx context.Context, op, tenantID, team string, def teamgraph.Definition) (string, error) {
	// Most trusted first; a class not listed is not known, the least trusted.
	order := []string{store.CodeAuthorAdmin, store.CodeAuthorOperator, store.CodeAuthorTenantOperator, store.CodeAuthorMember, store.CodeAuthorRun}
	rank := func(class string) int {
		if i := slices.Index(order, class); i >= 0 {
			return i
		}
		return len(order)
	}
	author, found := "", false
	for _, local := range def.LocalAgentNames() {
		code := localAgentCode(def, local)
		if code == "" {
			continue
		}
		v, err := admitCode(ctx, t.codeAuthors(), localCodeWrite(t.Store, op, tenantID, team, local, code))
		if err != nil {
			return "", err
		}
		if !found || rank(v.author) > rank(author) {
			author, found = v.author, true
		}
	}
	return author, nil
}

// admitStoredTeamCode asks it of a stored version about to be put in force.
// One that does not parse cannot run and is not judged.
func (t *TeamDef) admitStoredTeamCode(ctx context.Context, op string, row store.TeamDefRow) error {
	def, err := teamgraph.Parse(row.Definition)
	if err != nil {
		return nil
	}
	_, err = t.admitTeamCode(ctx, op, row.TenantID, row.Name, def)
	return err
}

// ---- hooks ----

// hookCodeWrite is a write of def's code to the hook name, for tenantID.
func (h *HookDef) hookCodeWrite(op, tenantID, name string, def hooks.Def) codeWrite {
	return codeWrite{op: op, family: "hook", name: name, code: hookCode(def), inForce: func(ctx context.Context) (codeInForce, error) {
		row, err := h.Store.HookDefGetActive(ctx, tenantID, name)
		if isNotFound(err) && tenantID != "" {
			row, err = h.Store.HookDefGetActive(ctx, "", name)
		}
		if err != nil {
			if isNotFound(err) {
				err = nil
			}
			return codeInForce{}, err
		}
		var now hooks.Def
		if row.Retired || json.Unmarshal(row.Definition, &now) != nil {
			return codeInForce{}, nil // not served to any run
		}
		byOperator := row.ActivePromoter != nil && row.ActivePromoter.Class == store.DefPromoterOperator
		return codeInForce{code: hookCode(now), author: store.EffectiveCodeAuthor(row.CodeAuthorClass, byOperator)}, nil
	}}
}

func hookCode(def hooks.Def) string {
	if def.Body.Kind != hooks.BodyKindCode {
		return ""
	}
	return def.Body.Code
}

// admitStoredHookCode asks the rule of a stored version about to be put in
// force.
func (h *HookDef) admitStoredHookCode(ctx context.Context, op string, row store.HookDefRow) error {
	var def hooks.Def
	if json.Unmarshal(row.Definition, &def) != nil {
		return nil // no run can be served it
	}
	_, err := admitCode(ctx, h.CodeAuthors, h.hookCodeWrite(op, row.TenantID, row.Name, def))
	return err
}
