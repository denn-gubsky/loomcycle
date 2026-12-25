package authz

import (
	"fmt"
	"net"
	"slices"
	"sort"
	"strings"
	"time"
)

// Subject is the principal a decision is about: its tenant, its subject id,
// its transitively closed group memberships (see Closure) and its token
// definition. Every field is server-derived (RFC EY §10 invariant 3).
type Subject struct {
	TenantID   string
	ID         string
	Groups     []string
	TokenDefID string
	// Class is the token class the set's baseline was chosen for
	// (aclres.ClassKey), set by the resolver that compiled it. It takes no
	// part in a decision; it lets a run that outlives its request — paused,
	// restored, restarted — have its caller's set compiled again.
	Class string
}

// Resource is the instance a decision is about. Name is in the type's
// selector shape (`chat/support`, `tenant:/kb/x`, `agent/chat/x`, `own`).
// TenantID is the tenant the resource belongs to ("" for an operator-global
// or shared resource, which any tenant may be allowed to read); Owner is the
// subject that owns it, for the owner_is_self condition.
type Resource struct {
	Type     string
	Name     string
	TenantID string
	Owner    string
}

// Context is what the surface knows about the request that a condition may
// consult. Now is required for time windows and binding expiry; a zero Now
// makes every time window false.
type Context struct {
	Transport   string
	Now         time.Time
	Interactive bool
	Tier        string
	UserTier    string
	SourceIP    net.IP
	Agent       string
	Depth       int
	// NoClient: the request has no client by nature (a schedule's fire, a
	// resumed or crash-recovered run, a maintenance pass), so SourceIP is
	// absent rather than unknown.
	NoClient bool
}

// Request is one question.
type Request struct {
	Subject  Subject
	Action   string
	Resource Resource
	Context  Context
}

// Outcome is the engine's answer before any ceiling.
type Outcome int

const (
	// NoMatch: no rule matched. Enforce mode denies; compat mode falls back
	// to the legacy scope gate.
	NoMatch Outcome = iota
	// Denied: at least one deny matched (or the tenant floor refused).
	Denied
	// Allowed: at least one allow matched and no deny did.
	Allowed
)

func (o Outcome) String() string {
	switch o {
	case Denied:
		return "deny"
	case Allowed:
		return "allow"
	}
	return "no_match"
}

// Reason names one matching rule.
type Reason struct {
	ACL       string `json:"acl"`
	Version   int    `json:"version,omitempty"`
	RuleIndex int    `json:"rule"`
	Effect    Effect `json:"effect"`
}

// Decision is the engine's answer. Reasons lists every matching rule, denies
// first, so Explain and the audit row say which rules decided. TenantFloor
// is set when the request crossed a tenant and no rule was read.
type Decision struct {
	Outcome     Outcome
	Reasons     []Reason
	TenantFloor bool
}

// Allow reports whether the outcome is Allowed.
func (d Decision) Allow() bool { return d.Outcome == Allowed }

// ACLVersion is an ACL with the version the store resolved for its name.
type ACLVersion struct {
	ACL     ACL
	Version int
}

// Input is what Compile needs: the principal, every binding that applies to
// it (the caller may pass more; Compile filters by Names, except_groups and
// expiry),
// the active version of every ACL a binding names, and the clock.
type Input struct {
	Subject  Subject
	Bindings []Binding
	ACLs     map[string]ACLVersion
	Now      time.Time
	// Version is the tenant's acl_version the inputs were read at; the
	// cache keys on it.
	Version int64
	// Baseline names the built-in list the resolver bound for the subject's
	// token class (one of the Baseline* names), "" when none was. Reported,
	// never consulted: the list applies through its binding like any other.
	Baseline string
	// Via says, per group of Subject.Groups, how the subject is in it
	// (ClosureVia). Reported, never consulted; nil when the compiler of the
	// input did not record it.
	Via map[string]string
	// Mode is the deployment's rollout mode (the resolver's), kept on the
	// set for ModeOf; "" when the compiler of the input did not say.
	Mode Mode
}

// AppliedList is one binding that contributed to an Effective set, with the
// version of the list it resolved to (0 for a built-in or config-declared
// list, which have none).
type AppliedList struct {
	Name    string
	Version int
	Binding Binding
}

// compiledRule is one rule of one ACL, ready to match.
type compiledRule struct {
	acl     string
	version int
	index   int
	effect  Effect
	actions map[string]bool
	sels    []selector
	when    *compiledCondition
}

// typeRules is the compiled rules that can touch one resource type, split
// by effect, plus a memo of exact-name literals for the condition-free
// rules so the hot path is a map read.
type typeRules struct {
	deny  []*compiledRule
	allow []*compiledRule
	// literalDeny / literalAllow: action → literal name → rules whose only
	// selector for this type is that literal and that carry no condition.
	literalDeny  map[string]map[string][]*compiledRule
	literalAllow map[string]map[string][]*compiledRule
}

// Effective is a principal's compiled rule set. It is immutable once built
// and safe for concurrent use; the surfaces cache one per (tenant, subject,
// acl_version) and stamp it on a run (RFC EY §3.7).
type Effective struct {
	Subject Subject
	Version int64
	byType  map[string]*typeRules
	// applied is the bindings that contributed, for Explain.
	applied []Binding
	// exemptions is the bindings that name the subject and that an
	// except_groups entry exempted it from (RFC HT D1), or would have but
	// for a list holding an allow (Void, D2), for Explain.
	exemptions []Exemption
	// missing is the ACL names bound but not supplied (retired or unknown),
	// which match nothing and which the doctor should name.
	missing []string
	// lists is applied with each binding's resolved list version, in
	// binding order, leaving out the bindings whose list is missing. It
	// answers "which lists apply to me, through what" without the store.
	lists []AppliedList
	// baseline and via are copied from the Input; see there.
	baseline string
	via      map[string]string
	// ceiling, when set, is a set every answer is also held to (Within): a
	// run that re-reads its caller's rules mid-run is never allowed more than
	// it started with.
	ceiling *Effective
	// mode is the deployment's rollout mode the set was compiled under
	// (Input.Mode): what ModeOf answers for a request nobody stamped.
	mode Mode
}

// Within returns e held to ceiling: the same subject, version, bindings and
// rules as e, but every answer is the meet of e's and ceiling's — denied
// when either denies, allowed only when both allow, no match otherwise (so
// enforce refuses it and compat falls back to the legacy answer, exactly as
// it would for either set alone). It is how a live run (LOOMCYCLE_ACL_LIVE)
// takes its caller's CURRENT rules without regaining anything the set it
// started with withheld. A nil ceiling, or e itself, returns e.
func (e *Effective) Within(ceiling *Effective) *Effective {
	if ceiling == nil || ceiling == e || e == nil {
		return e
	}
	out := *e
	out.ceiling = ceiling
	if e.ceiling != nil {
		// e is already held to a ceiling: keep it, under the new one too.
		out.ceiling = e.ceiling.Within(ceiling)
	}
	return &out
}

// HeldTo is the other subjects whose sets e is held to (Within), outermost
// first, each once: what a record of whose rules bind a run must name besides
// e.Subject. A ceiling that is an earlier set of the same subject is not one.
func (e *Effective) HeldTo() []SubjectRef {
	if e == nil || e.ceiling == nil {
		return nil
	}
	own := RefOf(e.Subject)
	var out []SubjectRef
	for c := e.ceiling; c != nil; c = c.ceiling {
		ref := RefOf(c.Subject)
		if ref == nil || (own != nil && ref.Same(*own)) || slices.ContainsFunc(out, ref.Same) {
			continue
		}
		out = append(out, *ref)
	}
	return out
}

// meet is the answer of two sets asked the same question: a deny from either
// decides (with every deny named), an allow needs both.
func meet(a, b Decision) Decision {
	switch {
	case a.Outcome == Denied || b.Outcome == Denied:
		var reasons []Reason
		for _, r := range append(append([]Reason(nil), a.Reasons...), b.Reasons...) {
			if r.Effect == Deny {
				reasons = append(reasons, r)
			}
		}
		return Decision{Outcome: Denied, Reasons: reasons, TenantFloor: a.TenantFloor || b.TenantFloor}
	case a.Outcome == Allowed && b.Outcome == Allowed:
		return Decision{Outcome: Allowed, Reasons: append(append([]Reason(nil), a.Reasons...), b.Reasons...)}
	}
	return Decision{Outcome: NoMatch}
}

func meetOutcome(a, b Outcome) Outcome {
	switch {
	case a == Denied || b == Denied:
		return Denied
	case a == Allowed && b == Allowed:
		return Allowed
	}
	return NoMatch
}

// Compile builds a principal's Effective set from its bindings and the ACLs
// they name. A binding to an ACL that is absent from in.ACLs matches
// nothing and is reported in Missing: a retired list silently granting is
// the failure this refuses.
func Compile(in Input) (*Effective, error) {
	e := &Effective{Subject: in.Subject, Version: in.Version, byType: map[string]*typeRules{}, baseline: in.Baseline, mode: in.Mode}
	if len(in.Via) > 0 {
		e.via = make(map[string]string, len(in.Via))
		for g, v := range in.Via {
			e.via[g] = v
		}
	}
	seenACL := map[string]bool{}
	for _, b := range in.Bindings {
		if !b.Names(in.Subject) || !b.Active(in.Now) {
			continue
		}
		if g := b.ExemptedBy(in.Subject); g != "" {
			// An exemption only lifts denies an operator made liftable (RFC
			// HT D2). On a list that holds an allow — one written around
			// the write-time checks: a config list edited later, a restored
			// row — it is void and the binding applies, which keeps every
			// deny (fails closed) and hands the exempt subject no more than
			// the list gives everyone else.
			av, ok := in.ACLs[b.ACL]
			void := ok && av.ACL.HasAllow()
			e.exemptions = append(e.exemptions, Exemption{Binding: b, Group: g, Void: void})
			if !void {
				continue
			}
		}
		e.applied = append(e.applied, b)
		if av, ok := in.ACLs[b.ACL]; ok {
			e.lists = append(e.lists, AppliedList{Name: b.ACL, Version: av.Version, Binding: b})
		}
		if seenACL[b.ACL] {
			continue // the same list bound twice contributes once
		}
		seenACL[b.ACL] = true
		av, ok := in.ACLs[b.ACL]
		if !ok {
			e.missing = append(e.missing, b.ACL)
			continue
		}
		if err := av.ACL.Validate(); err != nil {
			// A stored list that no longer validates (a dropped catalog
			// type) is refused rather than partially applied.
			return nil, fmt.Errorf("acl %s (version %d): %w", b.ACL, av.Version, err)
		}
		for i, r := range av.ACL.Rules {
			cr := &compiledRule{acl: av.ACL.Name, version: av.Version, index: i, effect: r.Effect,
				actions: make(map[string]bool, len(r.Actions)), when: compileCondition(r.When)}
			for _, a := range r.Actions {
				cr.actions[a] = true
			}
			perType := map[string][]selector{}
			for _, sel := range r.Resources {
				s, err := parseSelector(sel)
				if err != nil {
					return nil, fmt.Errorf("acl %s rule %d: %w", b.ACL, i, err)
				}
				perType[s.typ] = append(perType[s.typ], s)
			}
			for typ, sels := range perType {
				tr := e.byType[typ]
				if tr == nil {
					tr = &typeRules{literalDeny: map[string]map[string][]*compiledRule{}, literalAllow: map[string]map[string][]*compiledRule{}}
					e.byType[typ] = tr
				}
				// One compiled rule per type it touches, carrying only that
				// type's selectors, so a rule over several types matches
				// each independently.
				trc := &compiledRule{acl: cr.acl, version: cr.version, index: cr.index, effect: cr.effect, actions: cr.actions, sels: sels, when: cr.when}
				if cr.effect == Deny {
					tr.deny = append(tr.deny, trc)
				} else {
					tr.allow = append(tr.allow, trc)
				}
				if trc.when == nil && len(sels) == 1 && sels[0].literal != "" {
					memo := tr.literalAllow
					if cr.effect == Deny {
						memo = tr.literalDeny
					}
					for a := range cr.actions {
						if memo[a] == nil {
							memo[a] = map[string][]*compiledRule{}
						}
						memo[a][sels[0].literal] = append(memo[a][sels[0].literal], trc)
					}
				}
			}
		}
	}
	sort.Strings(e.missing)
	return e, nil
}

// Exemption is one binding that names a subject and that one of its
// except_groups exempted the subject from (RFC HT D1). Void: the binding's
// list holds an allow rule, so the exemption was not honoured and the
// binding applied (D2).
type Exemption struct {
	Binding Binding `json:"binding"`
	Group   string  `json:"group"`
	Void    bool    `json:"void,omitempty"`
}

// Exemptions returns the bindings an exemption took off the subject, and
// the void ones that still applied, for Explain.
func (e *Effective) Exemptions() []Exemption { return append([]Exemption(nil), e.exemptions...) }

// Missing returns the ACL names bound to the subject but not resolvable.
func (e *Effective) Missing() []string { return append([]string(nil), e.missing...) }

// Applied returns the bindings that contributed to the set.
func (e *Effective) Applied() []Binding { return append([]Binding(nil), e.applied...) }

// Lists returns the bindings that contributed with the version of the list
// each resolved to; a binding to a missing list is in Missing instead.
func (e *Effective) Lists() []AppliedList { return append([]AppliedList(nil), e.lists...) }

// Baseline names the built-in list bound for the subject's token class, ""
// when the set was compiled without one.
func (e *Effective) Baseline() string { return e.baseline }

// GroupVia returns how the subject is in each of its groups (ClosureVia),
// or nil when the set was compiled without that record.
func (e *Effective) GroupVia() map[string]string {
	if e.via == nil {
		return nil
	}
	out := make(map[string]string, len(e.via))
	for g, v := range e.via {
		out[g] = v
	}
	return out
}

// Decide answers one request against the compiled set.
//
// Order of checks (RFC EY §3.4): the tenant floor, then every deny, then
// every allow. Reasons carry every matching rule, denies first. Decide never
// reads the request's subject beyond the owner_is_self condition: the set
// was compiled for one subject and the caller must not reuse it for another
// (Effective.Subject says whose it is).
func (e *Effective) Decide(req Request) Decision {
	if e.ceiling != nil {
		return meet(e.decideOwn(req), e.ceiling.Decide(req))
	}
	return e.decideOwn(req)
}

func (e *Effective) decideOwn(req Request) Decision {
	if req.Resource.TenantID != "" && req.Resource.TenantID != e.Subject.TenantID {
		return Decision{Outcome: Denied, TenantFloor: true}
	}
	tr := e.byType[req.Resource.Type]
	if tr == nil {
		return Decision{Outcome: NoMatch}
	}
	spec, ok := catalogByName[req.Resource.Type]
	if !ok {
		return Decision{Outcome: NoMatch}
	}
	var reasons []Reason
	denied := false
	for _, r := range tr.deny {
		if r.matches(spec, &req) {
			denied = true
			reasons = append(reasons, Reason{ACL: r.acl, Version: r.version, RuleIndex: r.index, Effect: Deny})
		}
	}
	allowed := false
	for _, r := range tr.allow {
		if r.matches(spec, &req) {
			allowed = true
			reasons = append(reasons, Reason{ACL: r.acl, Version: r.version, RuleIndex: r.index, Effect: Allow})
		}
	}
	switch {
	case denied:
		return Decision{Outcome: Denied, Reasons: reasons}
	case allowed:
		return Decision{Outcome: Allowed, Reasons: reasons}
	}
	return Decision{Outcome: NoMatch}
}

// DeniesUnattended reports whether any deny rule matches req, for a step no
// caller stands behind (the removal policy's sweeper), which has no
// transport, source address, agent or tier: a condition the request cannot
// answer reads as holding, as a deny does in DecideScope, since a condition
// that could not be checked must never unlock. One it answers is decided.
// The ceiling's rules count too; the tenant floor does not (it names no
// resource).
func (e *Effective) DeniesUnattended(req Request) bool {
	return e.deniesUnattended(req, false)
}

// LiteralDeny is DeniesUnattended counting only a rule that names req's
// resource by its exact name — a literal selector, never a wildcard, a
// prefix or a whole scope. It tells a lock someone placed on one named
// resource from a broad restriction that happens to cover it.
func (e *Effective) LiteralDeny(req Request) bool {
	return e.deniesUnattended(req, true)
}

func (e *Effective) deniesUnattended(req Request, exact bool) bool {
	if e.ceiling != nil && e.ceiling.deniesUnattended(req, exact) {
		return true
	}
	tr := e.byType[req.Resource.Type]
	spec, ok := catalogByName[req.Resource.Type]
	if tr == nil || !ok {
		return false
	}
	for _, r := range tr.deny {
		if !r.actions[req.Action] || !r.when.holdsForScope(&req, true) {
			continue
		}
		for _, sel := range r.sels {
			hit := sel.matches(spec, req.Resource.Name)
			if exact {
				hit = sel.namesExactly(spec, req.Resource.Name)
			}
			if hit {
				return true
			}
		}
	}
	return false
}

// RestrictsOnly reports whether the list named acl, as compiled into e,
// carries at least one deny rule and no allow rule: binding it can only
// take away. A list e did not compile (not bound to the subject, or
// missing) restricts nothing.
func (e *Effective) RestrictsOnly(acl string) bool {
	deny := false
	for _, tr := range e.byType {
		for _, r := range tr.allow {
			if r.acl == acl {
				return false
			}
		}
		for _, r := range tr.deny {
			deny = deny || r.acl == acl
		}
	}
	return deny
}

// DecideScope answers a question about EVERY instance of one scope of a
// scoped type at once; Resource.Name is the bare scope (`tenant`). It is what
// an operation asks when it reaches a scope's instances without naming them
// first — a search, a fact walk, a raw query (RFC EZ §1.5 seam 5). It mirrors
// the type-level reading: a DENY matches when it names any instance of the
// scope (some of what the operation reaches is refused), an ALLOW only when it
// covers the whole scope. A type with no scopes is answered by Decide.
func (e *Effective) DecideScope(req Request) Decision {
	if e.ceiling != nil {
		return meet(e.decideScopeOwn(req), e.ceiling.DecideScope(req))
	}
	return e.decideScopeOwn(req)
}

func (e *Effective) decideScopeOwn(req Request) Decision {
	if req.Resource.TenantID != "" && req.Resource.TenantID != e.Subject.TenantID {
		return Decision{Outcome: Denied, TenantFloor: true}
	}
	spec, ok := catalogByName[req.Resource.Type]
	if !ok || !spec.isScoped() {
		return e.decideOwn(req)
	}
	tr := e.byType[req.Resource.Type]
	if tr == nil {
		return Decision{Outcome: NoMatch}
	}
	scope := req.Resource.Name
	var reasons []Reason
	denied, allowed := false, false
	for _, r := range tr.deny {
		if r.actions[req.Action] && r.touchesScope(scope, false) && r.when.holdsForScope(&req, true) {
			denied = true
			reasons = append(reasons, Reason{ACL: r.acl, Version: r.version, RuleIndex: r.index, Effect: Deny})
		}
	}
	for _, r := range tr.allow {
		if r.actions[req.Action] && r.touchesScope(scope, true) && r.when.holdsForScope(&req, false) {
			allowed = true
			reasons = append(reasons, Reason{ACL: r.acl, Version: r.version, RuleIndex: r.index, Effect: Allow})
		}
	}
	switch {
	case denied:
		return Decision{Outcome: Denied, Reasons: reasons}
	case allowed:
		return Decision{Outcome: Allowed, Reasons: reasons}
	}
	return Decision{Outcome: NoMatch}
}

// HasInstanceRules reports whether any rule on typ names only PART of scope
// (a selector with a path under the scope) or carries a condition. Without
// one, every instance of the scope gets the answer the bare scope gets, so a
// caller need not look up the instance's name to ask about it. ANY condition
// counts, not only the instance-dependent ones (owner_is_self): the per-
// instance question is exact either way, and keeping one list of
// "scope-decidable" fields in step with the condition set is a drift waiting
// to happen for a saving only on sets that carry conditions.
func (e *Effective) HasInstanceRules(typ, scope string) bool {
	if e.ceiling != nil && e.ceiling.HasInstanceRules(typ, scope) {
		return true
	}
	tr := e.byType[typ]
	if tr == nil {
		return false
	}
	for _, rules := range [][]*compiledRule{tr.deny, tr.allow} {
		for _, r := range rules {
			for _, s := range r.sels {
				if (s.scope == "*" || s.scope == scope) && (!coversScope(s) || r.when != nil) {
					return true
				}
			}
		}
	}
	return false
}

// touchesScope reports whether one of the rule's selectors names scope:
// any part of it, or — when whole is set — all of it.
func (r *compiledRule) touchesScope(scope string, whole bool) bool {
	for _, s := range r.sels {
		if s.scope != "*" && s.scope != scope {
			continue
		}
		if !whole || coversScope(s) {
			return true
		}
	}
	return false
}

// coversScope reports whether a scoped selector names every instance of its
// scope: no path, or the path `**`.
func coversScope(s selector) bool {
	return s.glob == nil || (len(s.glob) == 1 && s.glob[0] == "**")
}

// DenyPatterns returns the names of every UNCONDITIONAL deny selector on
// typ for action, as written (`support/**`, `Bash`), for a consumer that
// enforces with its own pattern list — the `skills:` allowlist takes `-glob`
// entries in the same `/`-segmented syntax. A conditional deny cannot be
// expressed as a pattern and is left to the per-call check.
func (e *Effective) DenyPatterns(typ, action string) []string {
	var out []string
	if e.ceiling != nil {
		out = e.ceiling.DenyPatterns(typ, action)
	}
	tr := e.byType[typ]
	if tr == nil {
		return out
	}
	for _, r := range tr.deny {
		if r.when != nil || !r.actions[action] {
			continue
		}
		for _, s := range r.sels {
			out = append(out, s.raw)
		}
	}
	return out
}

// AllowPatterns is DenyPatterns' twin: the names of every UNCONDITIONAL
// allow selector on typ for action, as written. A conditional allow is left
// out, as a conditional deny is there (HasConditionalRules reports both).
func (e *Effective) AllowPatterns(typ, action string) []string {
	tr := e.byType[typ]
	if tr == nil {
		return nil
	}
	var out []string
	for _, r := range tr.allow {
		if r.when != nil || !r.actions[action] {
			continue
		}
		for _, s := range r.sels {
			out = append(out, s.raw)
		}
	}
	return out
}

// HasConditionalRules reports whether a rule on typ for action carries a
// condition, so its answer depends on the request and no pattern list can
// state it.
func (e *Effective) HasConditionalRules(typ, action string) bool {
	tr := e.byType[typ]
	if tr == nil {
		return false
	}
	for _, rules := range [][]*compiledRule{tr.deny, tr.allow} {
		for _, r := range rules {
			if r.when != nil && r.actions[action] {
				return true
			}
		}
	}
	return false
}

// Quick is the hot-path form of Decide for a condition-free question about
// an exact name (a tool call, a volume binding): a map read when every rule
// that could match is a literal, else a full Decide. It returns the same
// outcome Decide would.
func (e *Effective) Quick(typ, action, name string) Outcome {
	if e.ceiling != nil {
		return meetOutcome(e.quickOwn(typ, action, name), e.ceiling.Quick(typ, action, name))
	}
	return e.quickOwn(typ, action, name)
}

func (e *Effective) quickOwn(typ, action, name string) Outcome {
	tr := e.byType[typ]
	if tr == nil {
		return NoMatch
	}
	// Any glob or conditional rule on this type means the memo is not
	// authoritative; fall back.
	for _, r := range tr.deny {
		if r.when != nil || len(r.sels) != 1 || r.sels[0].literal == "" {
			return e.decideOwn(Request{Subject: e.Subject, Action: action, Resource: Resource{Type: typ, Name: name}}).Outcome
		}
	}
	for _, r := range tr.allow {
		if r.when != nil || len(r.sels) != 1 || r.sels[0].literal == "" {
			return e.decideOwn(Request{Subject: e.Subject, Action: action, Resource: Resource{Type: typ, Name: name}}).Outcome
		}
	}
	if len(tr.literalDeny[action][name]) > 0 {
		return Denied
	}
	if len(tr.literalAllow[action][name]) > 0 {
		return Allowed
	}
	return NoMatch
}

// matches reports whether the rule applies to the request. At the type
// level (Name == AnyInstance) the two effects read differently, on purpose:
// an ALLOW matches when it names any instance of the type ("the principal
// may do this on something, so the route is reachable; the instance check
// decides which"), a DENY only when it covers every instance ("nothing of
// this type is permitted"). A deny on some instances is therefore neither at
// the type level, and the handler's instance question settles it.
func (r *compiledRule) matches(spec TypeSpec, req *Request) bool {
	if !r.actions[req.Action] {
		return false
	}
	hit := false
	if req.Resource.Name == AnyInstance && r.effect == Allow {
		hit = len(r.sels) > 0
	} else {
		for _, s := range r.sels {
			if s.matches(spec, req.Resource.Name) {
				hit = true
				break
			}
		}
	}
	if !hit {
		return false
	}
	return r.when.holds(req, r.effect == Deny)
}

// Semantic is the batch evaluation mode, AuthZEN 1.0's
// `options.evaluations_semantic`.
type Semantic string

const (
	ExecuteAll         Semantic = "execute_all"
	DenyOnFirstDeny    Semantic = "deny_on_first_deny"
	PermitOnFirstAllow Semantic = "permit_on_first_permit"
)

// DecideAll answers several requests. Under DenyOnFirstDeny it stops at the
// first non-allow (NoMatch counts as not allowed); under PermitOnFirstAllow
// at the first allow. Unevaluated entries are returned as NoMatch with no
// reasons, in request order.
func (e *Effective) DecideAll(reqs []Request, sem Semantic) []Decision {
	out := make([]Decision, len(reqs))
	for i, req := range reqs {
		out[i] = e.Decide(req)
		switch sem {
		case DenyOnFirstDeny:
			if out[i].Outcome != Allowed {
				return out
			}
		case PermitOnFirstAllow:
			if out[i].Outcome == Allowed {
				return out
			}
		}
	}
	return out
}

// Filter is the resource-search form (AuthZEN search/resource): the subset
// of candidates the subject is allowed the action on, in input order. A
// NoMatch candidate is kept only when fallback says so (compat mode passes
// the legacy answer; enforce mode passes false).
func (e *Effective) Filter(action string, candidates []Resource, ctx Context, fallback func(Resource) bool) []Resource {
	var out []Resource
	for _, r := range candidates {
		d := e.Decide(Request{Subject: e.Subject, Action: action, Resource: r, Context: ctx})
		switch d.Outcome {
		case Allowed:
			out = append(out, r)
		case NoMatch:
			if fallback != nil && fallback(r) {
				out = append(out, r)
			}
		}
	}
	return out
}

// Trace is one rule's part in an Explain: whether it matched and, if not,
// why not.
type Trace struct {
	ACL       string `json:"acl"`
	Version   int    `json:"version,omitempty"`
	RuleIndex int    `json:"rule"`
	Effect    Effect `json:"effect"`
	Matched   bool   `json:"matched"`
	Why       string `json:"why"`
	// Note flags a rule that does not do what it says: a selector naming
	// some instances of a pair no surface asks per instance (RFC GD D2).
	// Writes refuse such a rule; one stored earlier is explained so.
	Note string `json:"note,omitempty"`
}

// Explanation is Decide plus the full trace over every rule that names the
// resource's type, including the ones that did not match and why.
type Explanation struct {
	Decision Decision  `json:"decision"`
	Traces   []Trace   `json:"traces"`
	Missing  []string  `json:"missing_acls,omitempty"`
	Applied  []Binding `json:"applied_bindings"`
	// Exempted is the bindings an except_groups entry took off the subject
	// (and the void exemptions, which did not), RFC HT.
	Exempted []Exemption `json:"exempted_bindings,omitempty"`
}

// Explain answers a request and says why, rule by rule. It is for the
// operator console and the `acl explain` command; it is never on a hot path.
func (e *Effective) Explain(req Request) Explanation {
	ex := Explanation{Decision: e.Decide(req), Missing: e.Missing(), Applied: e.Applied(), Exempted: e.Exemptions()}
	if ex.Decision.TenantFloor {
		return ex
	}
	if e.ceiling != nil {
		// The ceiling's rules decide too; trace them first, then e's own.
		ex.Traces = e.ceiling.Explain(req).Traces
	}
	tr := e.byType[req.Resource.Type]
	spec := catalogByName[req.Resource.Type]
	if tr == nil {
		return ex
	}
	trace := func(r *compiledRule) {
		t := Trace{ACL: r.acl, Version: r.version, RuleIndex: r.index, Effect: r.effect}
		switch {
		case !r.actions[req.Action]:
			t.Why = "action not listed"
		case !(req.Resource.Name == AnyInstance && r.effect == Allow) && !selectorsHit(r.sels, spec, req.Resource.Name):
			t.Why = "no selector matches the resource"
		case !r.when.holds(&req, r.effect == Deny):
			t.Why = "condition does not hold"
		default:
			t.Matched = true
			t.Why = "matched"
		}
		if r.actions[req.Action] && namesSomeInstancesOnly(r.sels, spec, req.Action) {
			t.Note = typeLevelOnlyNote[r.effect]
		}
		ex.Traces = append(ex.Traces, t)
	}
	for _, r := range tr.deny {
		trace(r)
	}
	for _, r := range tr.allow {
		trace(r)
	}
	return ex
}

func selectorsHit(sels []selector, spec TypeSpec, name string) bool {
	for _, s := range sels {
		if s.matches(spec, name) {
			return true
		}
	}
	return false
}

// Mode is the deployment-wide (or per-tenant) rollout mode (RFC EY §12).
type Mode string

const (
	// ModeCompat: the legacy scope gate decides; an explicit deny is
	// honoured on top of it. The default (owner decision D2).
	ModeCompat Mode = "compat"
	// ModeShadow: the legacy gate decides; the engine's answer is computed
	// and every divergence is audited.
	ModeShadow Mode = "shadow"
	// ModeEnforce: the engine decides; NoMatch is deny.
	ModeEnforce Mode = "enforce"
)

// ParseMode reads a mode from configuration. Empty is compat.
func ParseMode(s string) (Mode, error) {
	switch strings.TrimSpace(strings.ToLower(s)) {
	case "", "compat":
		return ModeCompat, nil
	case "shadow":
		return ModeShadow, nil
	case "enforce":
		return ModeEnforce, nil
	}
	return "", fmt.Errorf("LOOMCYCLE_ACL: %q is not one of compat, shadow, enforce", s)
}

// Strictness orders the modes by what they refuse: shadow (the scope gate
// alone; a deny is only logged) < compat (the scope gate plus every explicit
// deny) < enforce (the engine; no matching rule refuses). It is not the
// rollout order. A tenant's acl_modes entry may only raise its mode above the
// deployment's by this order (RFC EZ P5), so no entry drops a deny.
func (m Mode) Strictness() int {
	switch m {
	case ModeShadow:
		return 0
	case ModeEnforce:
		return 2
	}
	return 1
}

// TenantMode is a tenant's mode: its entry in modes when that is stricter
// than the deployment's, else the deployment's. A tenantless principal
// (legacy, open mode) gets the deployment's. The floor is applied here as
// well as at config load, so a map that skipped validation cannot lower it.
func TenantMode(deployment Mode, modes map[string]Mode, tenant string) Mode {
	if tenant == "" {
		return deployment
	}
	if m, ok := modes[tenant]; ok && m.Strictness() > deployment.Strictness() {
		return m
	}
	return deployment
}

// Resolve folds the engine's outcome and the legacy answer into the final
// yes/no under a mode. legacy is what the scope gate says today.
//
//	compat:  deny if the engine denied; else legacy.
//	shadow:  legacy (the caller audits a divergence when engine != legacy).
//	enforce: the engine; NoMatch is deny.
func Resolve(mode Mode, d Decision, legacy bool) bool {
	switch mode {
	case ModeEnforce:
		return d.Outcome == Allowed
	case ModeShadow:
		return legacy
	default:
		if d.Outcome == Denied {
			return false
		}
		return legacy
	}
}

// Diverges reports whether the engine's answer differs from the legacy one
// in a way shadow mode should record: an engine deny where legacy allowed,
// or an engine allow where legacy denied. NoMatch is never a divergence (the
// engine has nothing to say).
func Diverges(d Decision, legacy bool) bool {
	switch d.Outcome {
	case Denied:
		return legacy
	case Allowed:
		return !legacy
	}
	return false
}

// namesSomeInstancesOnly reports whether a selector of sels names only some
// instances of a type-level-only pair (action of spec's type).
func namesSomeInstancesOnly(sels []selector, spec TypeSpec, action string) bool {
	if !IsTypeLevelOnly(spec.Name, action) {
		return false
	}
	for _, s := range sels {
		if s.typ == spec.Name && !s.matches(spec, AnyInstance) {
			return true
		}
	}
	return false
}

// typeLevelOnlyNote is what such a rule does instead of what it says.
var typeLevelOnlyNote = map[Effect]string{
	Deny:  "its selector names some instances of a verb asked only of every instance, so this deny refuses nothing; name the type's * to refuse it",
	Allow: "its selector names some instances of a verb asked only of every instance, so this allow admits every instance",
}
