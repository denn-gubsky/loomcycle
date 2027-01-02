package authz

import (
	"context"
	"testing"
)

func TestHTTPSurface_RepresentativeRoutes(t *testing.T) {
	cases := []struct {
		method, path string
		want         Surface
		governed     bool
	}{
		{"POST", "/v1/runs", typeLevel("run", "agent"), true},
		{"GET", "/v1/runs", typeLevel("read", "run"), true},
		// RFC FA P4: the gate list is governed; the external gate's own
		// routes authenticate by the gate's signature, before any principal.
		{"GET", "/v1/_authgate", instance("read", "runtime", "config"), true},
		{"GET", "/v1/_authgate/local/invites", instance("manage", "principal", "user:*"), true},
		{"POST", "/v1/_auth/assert", Surface{}, false},
		{"POST", "/v1/_auth/revoke", Surface{}, false},
		{"POST", "/v1/_auth/sync", Surface{}, false},
		{"GET", "/v1/_auth/complete/hr", Surface{}, false},
		{"GET", "/v1/_auth/login/hr", Surface{}, false},
		{"POST", "/v1/runs:batch", typeLevel("run", "agent"), true},
		{"GET", "/v1/runs/r1/stream", typeLevel("read", "run"), true},
		{"POST", "/v1/runs/r1/input", typeLevel("steer", "run"), true},
		{"POST", "/v1/runs/r1/interrupts/i1/resolve", typeLevel("steer", "run"), true},
		{"DELETE", "/v1/runs/r1/tree", typeLevel("delete", "run"), true},
		{"POST", "/v1/sessions/s1/messages", typeLevel("run", "agent"), true},
		{"DELETE", "/v1/sessions/s1", typeLevel("delete", "run"), true},
		{"POST", "/v1/agents/a1/cancel", typeLevel("cancel", "run"), true},
		{"GET", "/v1/agents/chat/channels", typeLevel("subscribe", "channel"), true},
		{"POST", "/v1/users/u1/channels/ops/publish", instance("publish", "channel", "ops"), true},
		{"GET", "/v1/users/u1/channels/ops/peek", instance("subscribe", "channel", "ops"), true},
		{"POST", "/v1/chat/completions", instance("use", "gateway", "chat"), true},
		{"POST", "/v1/embeddings", instance("use", "gateway", "embeddings"), true},
		{"POST", "/v1/_agentdef", instance("read", "def", "agent/*"), true},
		// Every acldef op is a POST with the op in the body: the route asks
		// read, and the handler asks author or retire of the named list.
		{"POST", "/v1/_acldef", instance("read", "def", "acl/*"), true},
		{"GET", "/v1/_acldef/names", instance("read", "def", "acl/*"), true},
		{"GET", "/v1/_aclbinding", instance("read", "def", "acl/*"), true},
		// Writes ask read at the route, like acldef and the RPCs; the operation
		// asks author.
		{"POST", "/v1/_aclbinding", instance("read", "def", "acl/*"), true},
		{"DELETE", "/v1/_aclbinding/b1", instance("read", "def", "acl/*"), true},
		{"POST", "/v1/_groups", instance("read", "principal", "group:*"), true},
		{"GET", "/v1/_a2aservercarddef/names", instance("read", "def", "a2aserver/*"), true},
		// A name that ends in "def" but has its own question must not fall into
		// the generic `_<family>def` → read case (a switch takes the first
		// matching case, so explicit cases below it were dead).
		{"POST", "/v1/_credentialdef", typeLevel("use", "credential"), true},
		{"GET", "/v1/_agentdef/chat/overridable", typeLevel("read", "agent"), true},
		{"GET", "/v1/_teamdef/t1/channels", typeLevel("subscribe", "channel"), true},
		{"POST", "/v1/_operatortokendef", instance("read", "principal", "token:*"), true},
		{"POST", "/v1/_channels/ops/publish", instance("publish", "channel", "ops"), true},
		{"PATCH", "/v1/_channels/ops", instance("manage", "channel", "ops"), true},
		{"POST", "/v1/_channels/_await", typeLevel("await", "channel"), true},
		{"GET", "/v1/_memory/scopes", typeLevel("read", "memory"), true},
		{"PUT", "/v1/_memory/scopes/user/u1/keys/k", typeLevel("write", "memory"), true},
		{"POST", "/v1/_memory/repair-tenant", instance("manage", "runtime", "tenants"), true},
		{"POST", "/v1/_document", typeLevel("read", "document"), true},
		{"GET", "/v1/_document/feed", typeLevel("read", "document"), true},
		{"POST", "/v1/_document/reindex", typeLevel("write", "document"), true},
		{"POST", "/v1/_document/project", typeLevel("write", "document"), true},
		{"PUT", "/v1/_limits", instance("manage", "runtime", "limits"), true},
		{"GET", "/v1/_limits", instance("read", "runtime", "limits"), true},
		{"PUT", "/v1/_walk_groups", instance("manage", "runtime", "limits"), true},
		{"GET", "/v1/_walk_groups", instance("read", "runtime", "limits"), true},
		{"POST", "/v1/_users", instance("manage", "principal", "user:*"), true},
		// RFC IP: a guest is asked about as the user it is, not as "guests".
		{"GET", "/v1/_users/guests", instance("read", "principal", "user:*"), true},
		{"POST", "/v1/_users/guests", instance("manage", "principal", "user:*"), true},
		{"PATCH", "/v1/_users/guests/guest:pool:alice", instance("manage", "principal", "user:guest:pool:alice"), true},
		{"DELETE", "/v1/_users/guests/guest:pool:alice", instance("manage", "principal", "user:guest:pool:alice"), true},
		{"GET", "/v1/_users/invitations", instance("read", "principal", "user:*"), true},
		{"POST", "/v1/_users/invitations", instance("manage", "principal", "user:*"), true},
		{"DELETE", "/v1/_users/invitations/giv_1", instance("manage", "principal", "user:*"), true},
		{"POST", "/v1/_users/alice/tokens", instance("mint", "principal", "user:alice"), true},
		{"GET", "/v1/_users/alice", instance("read", "principal", "user:alice"), true},
		// RFC FA D14: a user's sign-in identities are the user plane's like
		// the rest; linking one is taking over the account.
		{"GET", "/v1/_users/alice/identities", instance("read", "principal", "user:alice"), true},
		{"POST", "/v1/_users/alice/identities", instance("manage", "principal", "user:alice"), true},
		{"DELETE", "/v1/_users/alice/identities/google", instance("manage", "principal", "user:alice"), true},
		{"POST", "/v1/_users/alice/approve", instance("manage", "principal", "user:alice"), true},
		// A user's app sign-ins: listing is reading the user, ending one is
		// managing it. The caller's own under /v1/_me ask nothing, as /v1/_me.
		{"GET", "/v1/_users/alice/app-sign-ins", instance("read", "principal", "user:alice"), true},
		{"DELETE", "/v1/_users/alice/app-sign-ins/fam1", instance("manage", "principal", "user:alice"), true},
		{"GET", "/v1/_me/app-sign-ins", Surface{}, false},
		{"GET", "/v1/_me/tenants", Surface{}, false},
		{"POST", "/v1/_me/tenant", Surface{}, false},
		{"DELETE", "/v1/_me/app-sign-ins/fam1", Surface{}, false},
		{"POST", "/v1/_snapshots", instance("manage", "runtime", "snapshot"), true},
		{"GET", "/v1/_events", instance("read", "runtime", "events"), true},
		{"GET", "/v1/_audit", instance("read", "runtime", "audit"), true},
		{"POST", "/v1/_mcp", instance("use", "transport", "mcp"), true},
		{"POST", "/v1/_decide", instance("use", "gateway", "decide"), true},
		{"POST", "/v1/audio/speech", instance("use", "gateway", "speech"), true},
		{"POST", "/v1/audio/transcriptions", instance("use", "gateway", "transcription"), true},
		{"GET", "/v1/_speech", Surface{}, false},
		{"GET", "/v1/_me", Surface{}, false},
		{"GET", "/v1/config", Surface{}, false},
		{"GET", "/healthz", Surface{}, false},
		{"GET", "/readyz", Surface{}, false},
		{"GET", "/metrics", instance("read", "runtime", "metrics"), true},
		{"GET", "/ui/", Surface{}, false},
		{"POST", "/v1/_authz/evaluation", Surface{}, false},
		{"POST", "/v1/_calc", Surface{}, false},
	}
	for _, c := range cases {
		got, governed := HTTPSurface(c.method, c.path)
		if governed != c.governed || got != c.want {
			t.Errorf("HTTPSurface(%s %s) = %+v, %v; want %+v, %v", c.method, c.path, got, governed, c.want, c.governed)
		}
	}
}

func TestSurfaces_EveryMappedPairIsInTheCatalog(t *testing.T) {
	routes := []struct{ m, p string }{
		{"POST", "/v1/runs"}, {"GET", "/v1/runs"}, {"POST", "/v1/runs/x/retune"}, {"POST", "/v1/runs/x/review"},
		{"POST", "/v1/runs/x/compact"}, {"POST", "/v1/runs/x/cancel"}, {"PUT", "/v1/runs/x/breakpoints"},
		{"POST", "/v1/_skilldef"}, {"POST", "/v1/_schedules/x/run-now"}, {"GET", "/v1/_schedules/list-all"},
		{"POST", "/v1/_channels"}, {"GET", "/v1/_channels"}, {"POST", "/v1/_channels/x/ack"}, {"POST", "/v1/_channels/_broadcast"},
		{"POST", "/v1/_path"}, {"GET", "/v1/_volumes"}, {"POST", "/v1/_volumedef"}, {"POST", "/v1/_credentialdef"},
		{"POST", "/v1/_crypto"}, {"GET", "/v1/_usage"}, {"DELETE", "/v1/_retention/overrides"}, {"POST", "/v1/_erasure"},
		{"GET", "/v1/_routing"}, {"POST", "/v1/_config/reload"}, {"GET", "/v1/_presets"}, {"GET", "/v1/_tenants"},
		{"POST", "/v1/_pause"}, {"GET", "/v1/_state"}, {"GET", "/v1/_metrics/summary"}, {"GET", "/v1/_resident"},
		{"POST", "/v1/_resident/x/close"}, {"GET", "/v1/_runnable-agents"}, {"GET", "/v1/_library/skills"},
		{"GET", "/v1/_library/mcp-servers"}, {"POST", "/v1/_history"}, {"POST", "/v1/_evaluation"},
		{"GET", "/v1/_ontology"}, {"POST", "/v1/_ontology/adopt"}, {"POST", "/v1/_ontology/subjects/merge"}, {"POST", "/v1/_ontology/subjects/principal"}, {"POST", "/v1/_ontology/plan"}, {"POST", "/v1/_ontology/rollback"}, {"GET", "/v1/_ontology/job"}, {"POST", "/v1/_ontology/job/resume"}, {"GET", "/v1/_ontology/releases"}, {"GET", "/v1/_ontology/releases/3"}, {"GET", "/v1/_ontology/releases/diff"}, {"GET", "/v1/_ontology/schemes/concepts"}, {"POST", "/v1/_ontology/schemes/document"}, {"POST", "/v1/_ontology/schemes/move"}, {"GET", "/v1/_statements/review"}, {"POST", "/v1/_statements/rule"}, {"POST", "/v1/_statements/revert"}, {"GET", "/v1/_statements/rulings"}, {"POST", "/v1/_statements/apply_policy"}, {"POST", "/v1/_webhooks/x/test"},
		{"GET", "/v1/_groups"}, {"POST", "/v1/_acldef"}, {"GET", "/v1/_acldef/names"},
	}
	for _, r := range routes {
		s, ok := HTTPSurface(r.m, r.p)
		if !ok {
			t.Errorf("%s %s is not governed", r.m, r.p)
			continue
		}
		if !ValidVerb(s.Type, s.Action) {
			t.Errorf("%s %s → %s %s: not a catalog pair", r.m, r.p, s.Action, s.Type)
		}
		if s.Name != AnyInstance {
			if _, err := parseSelector(s.Type + ":" + s.Name); err != nil {
				t.Errorf("%s %s → %s:%s: %v", r.m, r.p, s.Type, s.Name, err)
			}
		}
	}
	for _, rpc := range []string{"Run", "Continue", "StreamRun", "DeleteRunTree", "Decide", "PublishChannel", "AgentDef", "Memory", "OperatorTokenDef", "RestoreSnapshot", "UsageReport", "DirectoryTenants", "History", "Crypto", "TeamDef", "VolumeDef", "AwaitChannels", "GroupDef", "AclDef", "AclBinding", "MergeSubjects", "BindSubjectPrincipal", "PlanOntology", "ApplyOntologyRollback", "AcceptOntologyChange", "MoveOntologyScheme", "OntologySchemeTree", "OntologyPlacements", "CreateOntologySchemeDocument", "ListOntologyReleases", "DiffOntologyReleases", "GetOntologyJob", "ResumeOntologyJob", "RefitLensMap", "ListReviewQueue", "RuleStatements", "RevertRuling", "ListRulings", "ApplyReviewPolicy"} {
		s, ok := GRPCSurface(rpc)
		if !ok || !ValidVerb(s.Type, s.Action) {
			t.Errorf("GRPCSurface(%s) = %+v, %v", rpc, s, ok)
		}
	}
	for _, rpc := range []string{"Health", "Config", "Authz", "NoSuchRPC"} {
		if _, ok := GRPCSurface(rpc); ok {
			t.Errorf("GRPCSurface(%s) should be ungoverned", rpc)
		}
	}
}

func TestAnyInstance_MatchesOnlyCoveringSelectors(t *testing.T) {
	cases := map[string]bool{
		"agent:*": true, "agent:**": true, "agent:admin/*": false, "agent:x": false,
		"memory:*": true, "memory:tenant": false, "memory:*:x*": false,
		"document:*": true, "document:tenant:/kb/**": false,
		"run:*": true, "run:own": false,
		"def:*": true, "def:agent/*": false,
	}
	for sel, want := range cases {
		s, err := parseSelector(sel)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.matches(catalogByName[s.typ], AnyInstance); got != want {
			t.Errorf("%q matches AnyInstance = %v, want %v", sel, got, want)
		}
	}
}

// At the type level an allow on SOME instances makes the route reachable,
// a deny on SOME instances is nothing, and a deny on ALL instances refuses.
func TestDecide_TypeLevelSemantics(t *testing.T) {
	partialAllow := ACL{Name: "pa", Rules: []Rule{{Effect: Allow, Actions: []string{"read"}, Resources: []string{"run:own"}}}}
	partialDeny := ACL{Name: "pd", Rules: []Rule{{Effect: Deny, Actions: []string{"run"}, Resources: []string{"agent:admin/*"}}}}
	fullDeny := ACL{Name: "fd", Rules: []Rule{{Effect: Deny, Actions: []string{"invoke"}, Resources: []string{"tool:*"}}}}
	e, err := Compile(Input{Subject: Subject{TenantID: "t", ID: "u"},
		Bindings: []Binding{{ACL: "pa", SubjectKind: SubjectTenant}, {ACL: "pd", SubjectKind: SubjectTenant}, {ACL: "fd", SubjectKind: SubjectTenant}},
		ACLs:     map[string]ACLVersion{"pa": {ACL: partialAllow}, "pd": {ACL: partialDeny}, "fd": {ACL: fullDeny}}, Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	if got := ask(e, "read", "run", AnyInstance); got != Allowed {
		t.Errorf("partial allow at type level = %v, want allowed", got)
	}
	if got := ask(e, "run", "agent", AnyInstance); got != NoMatch {
		t.Errorf("partial deny at type level = %v, want no_match", got)
	}
	if got := ask(e, "invoke", "tool", AnyInstance); got != Denied {
		t.Errorf("full deny at type level = %v, want denied", got)
	}
	// The instance questions are unchanged.
	if ask(e, "run", "agent", "admin/x") != Denied || ask(e, "read", "run", "tenant") != NoMatch {
		t.Error("instance questions")
	}
}

func TestEvaluate_PerMode(t *testing.T) {
	deny := ACL{Name: "d", Rules: []Rule{{Effect: Deny, Actions: []string{"read"}, Resources: []string{"run:*"}}}}
	allow := ACL{Name: "a", Rules: []Rule{{Effect: Allow, Actions: []string{"steer"}, Resources: []string{"run:*"}}}}
	eff, err := Compile(Input{Subject: Subject{TenantID: "t", ID: "u"}, Bindings: []Binding{{ACL: "d", SubjectKind: SubjectTenant}, {ACL: "a", SubjectKind: SubjectTenant}},
		ACLs: map[string]ACLVersion{"d": {ACL: deny}, "a": {ACL: allow}}, Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	read := typeLevel("read", "run")
	steer := typeLevel("steer", "run")
	cancel := typeLevel("cancel", "run")
	for _, c := range []struct {
		mode             Mode
		surface          Surface
		eff              *Effective
		allowed, unavail bool
		diverged         bool
	}{
		{ModeCompat, read, eff, false, false, false},  // explicit deny holds in compat
		{ModeCompat, cancel, eff, true, false, false}, // no match → legacy (true)
		{ModeCompat, read, nil, true, false, false},   // no set → legacy
		{ModeShadow, read, eff, true, false, true},    // legacy decides, divergence noted
		{ModeShadow, steer, eff, true, false, false},
		{ModeEnforce, steer, eff, true, false, false},
		{ModeEnforce, cancel, eff, false, false, false}, // no match → deny
		{ModeEnforce, read, nil, false, true, false},    // no set → unavailable
	} {
		ctx := WithTransport(WithMode(context.Background(), c.mode), "http")
		res := EvaluateSurface(ctx, c.eff, c.surface, true)
		if res.Allowed != c.allowed || res.Unavailable != c.unavail || res.Diverged != c.diverged {
			t.Errorf("%s %s: %+v, want allowed=%v unavailable=%v diverged=%v", c.mode, c.surface.Action, res, c.allowed, c.unavail, c.diverged)
		}
	}
	// The unstamped default is the floor itself, asked on purpose.
	t.Setenv(UnstampedLogEnv, "")
	if ModeFrom(context.Background()) != ModeCompat || TransportFrom(context.Background()) != "" {
		t.Error("ctx defaults")
	}
}

// The gate fills the clock and the transport it decides with: a deny bound to
// a transport holds there and nowhere else, and a time window is read
// against the gate's own clock.
func TestEvaluate_TheGateSuppliesTheClockAndTheTransport(t *testing.T) {
	everyDay := []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}
	acl := ACL{Name: "d", Rules: []Rule{
		{Effect: Deny, Actions: []string{"read"}, Resources: []string{"run:*"}, When: &Condition{Transport: []string{"grpc"}}},
		{Effect: Deny, Actions: []string{"steer"}, Resources: []string{"run:*"}, When: &Condition{Time: &TimeWindow{Days: everyDay}}},
	}}
	eff, err := Compile(Input{Subject: Subject{TenantID: "t", ID: "u"}, Bindings: []Binding{{ACL: "d", SubjectKind: SubjectTenant}},
		ACLs: map[string]ACLVersion{"d": {ACL: acl}}, Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithMode(context.Background(), ModeCompat)
	if EvaluateSurface(WithTransport(ctx, "grpc"), eff, typeLevel("read", "run"), true).Allowed {
		t.Error("a deny bound to grpc did not hold on grpc")
	}
	if !EvaluateSurface(WithTransport(ctx, "http"), eff, typeLevel("read", "run"), true).Allowed {
		t.Error("a deny bound to grpc held on http")
	}
	if EvaluateSurface(WithTransport(ctx, "http"), eff, typeLevel("steer", "run"), true).Allowed {
		t.Error("a deny for every day of the week did not hold: the gate supplied no clock")
	}
}

// The gate reads the run facts the entry points stamp: an allow bounded by
// depth or interactivity holds only for a run it describes — before, with no
// facts read, every run read as top-level and non-interactive, so both
// allows held at any depth and in an interactive run.
func TestEvaluate_RunFactsDecideDepthAndInteractiveAllows(t *testing.T) {
	no := false
	acl := ACL{Name: "a", Rules: []Rule{
		{Effect: Allow, Actions: []string{"invoke"}, Resources: []string{"tool:Bash"}, When: &Condition{Depth: &DepthBound{Max: 0}}},
		{Effect: Allow, Actions: []string{"invoke"}, Resources: []string{"tool:Read"}, When: &Condition{Interactive: &no}},
	}}
	eff, err := Compile(Input{Subject: Subject{TenantID: "t", ID: "u"}, Bindings: []Binding{{ACL: "a", SubjectKind: SubjectTenant}},
		ACLs: map[string]ACLVersion{"a": {ACL: acl}}, Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(f RunFacts, tool string) bool {
		ctx := WithRunFacts(WithMode(context.Background(), ModeEnforce), f)
		return Evaluate(ctx, eff, "invoke", Resource{Type: "tool", Name: tool}, true).Allowed
	}
	if !ask(RunFacts{}, "Bash") || ask(RunFacts{Depth: 1}, "Bash") {
		t.Error("allow depth<=0: want it at depth 0 only")
	}
	if !ask(RunFacts{}, "Read") || ask(RunFacts{Interactive: true}, "Read") {
		t.Error("allow interactive:false: want it for a run that is not interactive only")
	}
}

// No surface stamps a model or user tier (a run request names its own), so a
// rule conditioned on one is inert: its allow never grants and its deny never
// refuses — what such a stored rule did before writes refused it (RFC FY
// Part E).
func TestEvaluate_ATierConditionedRuleIsInert(t *testing.T) {
	acl := ACL{Name: "a", Rules: []Rule{
		{Effect: Allow, Actions: []string{"invoke"}, Resources: []string{"tool:Bash"}, When: &Condition{UserTier: []string{"pro"}}},
		{Effect: Allow, Actions: []string{"invoke"}, Resources: []string{"tool:Read"}, When: &Condition{Tier: []string{"high"}}},
		{Effect: Deny, Actions: []string{"invoke"}, Resources: []string{"tool:Grep"}, When: &Condition{UserTier: []string{"free"}}},
		{Effect: Deny, Actions: []string{"read"}, Resources: []string{"memory:tenant"}, When: &Condition{Tier: []string{"low"}}},
	}}
	eff, err := Compile(Input{Subject: Subject{TenantID: "t", ID: "u"}, Bindings: []Binding{{ACL: "a", SubjectKind: SubjectTenant}},
		ACLs: map[string]ACLVersion{"a": {ACL: acl}}, Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithRunFacts(WithMode(context.Background(), ModeEnforce), RunFacts{Agent: "worker"})
	for _, tool := range []string{"Bash", "Read"} {
		if Evaluate(ctx, eff, "invoke", Resource{Type: "tool", Name: tool}, true).Allowed {
			t.Errorf("an allow on a tier granted %s", tool)
		}
	}
	compat := WithMode(ctx, ModeCompat)
	if !Evaluate(compat, eff, "invoke", Resource{Type: "tool", Name: "Grep"}, true).Allowed {
		t.Error("a deny on a user tier refused: it must be inert")
	}
	if !EvaluateScope(compat, eff, "read", Resource{Type: "memory", Name: "tenant"}, true).Allowed {
		t.Error("a deny on a tier refused a scope question: it must be inert")
	}
}

// A source_cidr condition on a request with no client by nature (a
// schedule's fire, a resume) holds for neither effect; on a request whose
// client is unknown it fails a deny closed.
func TestEvaluate_SourceCIDRWithNoClientHoldsForNeitherEffect(t *testing.T) {
	acl := ACL{Name: "a", Rules: []Rule{
		{Effect: Deny, Actions: []string{"invoke"}, Resources: []string{"tool:Bash"}, When: &Condition{SourceCIDR: []string{"198.51.100.0/24"}}},
		{Effect: Allow, Actions: []string{"invoke"}, Resources: []string{"tool:Read"}, When: &Condition{SourceCIDR: []string{"0.0.0.0/0"}}},
	}}
	eff, err := Compile(Input{Subject: Subject{TenantID: "t", ID: "u"}, Bindings: []Binding{{ACL: "a", SubjectKind: SubjectTenant}},
		ACLs: map[string]ACLVersion{"a": {ACL: acl}}, Now: testNow})
	if err != nil {
		t.Fatal(err)
	}
	compat := WithMode(context.Background(), ModeCompat)
	if !Evaluate(WithNoClient(compat), eff, "invoke", Resource{Type: "tool", Name: "Bash"}, true).Allowed {
		t.Error("a blocklist deny refused a request with no client")
	}
	if Evaluate(compat, eff, "invoke", Resource{Type: "tool", Name: "Bash"}, true).Allowed {
		t.Error("a request whose client is unknown slipped the deny")
	}
	if Evaluate(WithNoClient(WithMode(context.Background(), ModeEnforce)), eff, "invoke", Resource{Type: "tool", Name: "Read"}, true).Allowed {
		t.Error("an allow on an address granted a request with no client")
	}
}

// A memory search is a read on every transport: the route asked write, while
// the Memory tool's search op asks read over gRPC and MCP. A team-channel
// release asks manage, as the RPC and every other channel's release do.
func TestHTTPSurface_TwinsAskWhatTheirOperationDoes(t *testing.T) {
	for _, c := range []struct{ method, path, want string }{
		{"POST", "/v1/_memory/search", "read memory:*"},
		{"PUT", "/v1/_memory/scopes/user/u/keys/k", "write memory:*"},
		{"POST", "/v1/_teamdef/t/channels/c/release", "manage channel:*"},
		{"GET", "/v1/_teamdef/t/channels/c/peek", "subscribe channel:*"},
		{"GET", "/v1/_teamdef/t/channels", "subscribe channel:*"},
	} {
		s, ok := HTTPSurface(c.method, c.path)
		if got := s.Action + " " + s.Type + ":" + s.Name; !ok || got != c.want {
			t.Errorf("%s %s asks %q (%v), want %q", c.method, c.path, got, ok, c.want)
		}
	}
	if s, _ := GRPCSurface("RetentionOverride"); s.Action != "read" {
		t.Errorf("RetentionOverride asks %v at the RPC, want its list op's read", s)
	}
}
