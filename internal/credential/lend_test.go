package credential

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/runident"
)

const (
	lendParent = "x/orchestrator"
	lendChild  = "x/reviewer"
	lendTarget = "https://git.example.com/acme/app"
)

type lendAudit struct {
	mu     sync.Mutex
	events []audit.Event
}

func (a *lendAudit) Record(ev audit.Event) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, ev)
	return nil
}

func (a *lendAudit) all() []audit.Event {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]audit.Event(nil), a.events...)
}

// lendEngine stores the tenant's "forge" (value "tenant-token") and the
// parent's "forge" (value "parent-token", restricted to git.example.com,
// lent to the child).
func lendEngine(t *testing.T) (*Engine, *lendAudit) {
	t.Helper()
	e := newEngine(t, testKey(1))
	rec := &lendAudit{}
	e.SetAudit(rec)
	ctx := context.Background()
	if _, err := e.PutInline(ctx, Identity{TenantID: "t", Scope: "tenant", Name: "forge"}, "tenant-token", nil, nil, nil); err != nil {
		t.Fatalf("tenant put: %v", err)
	}
	allowed := normAllowed(t, e)
	lendTo := []string{lendChild}
	if _, err := e.PutInlineLendTo(ctx, parentForge(), "parent-token", nil, &allowed, nil, &lendTo); err != nil {
		t.Fatalf("parent put: %v", err)
	}
	return e, rec
}

func parentForge() Identity {
	return Identity{TenantID: "t", Scope: "agent", ScopeID: lendParent, Name: "forge"}
}

// childCtx is the ctx of a child run with no user scope (a webhook's) whose
// parent lent it names.
func childCtx(names ...string) context.Context {
	ident := runident.Identity{TenantID: "t", UserID: "webhook-user", CredentialsNoUserScope: true, LendEligible: true}
	if names != nil {
		ident.CredentialLend = &runident.CredentialLend{Parent: lendParent, Child: lendChild, Names: names}
	}
	return netguard.WithPinnable(runident.WithRunID(runident.With(context.Background(), ident), "run-child"))
}

func TestLend_ListedChildResolvesTheParentsCredentialAndTheAuditNamesBoth(t *testing.T) {
	e, rec := lendEngine(t)
	res, found, err := e.ResolveFor(childCtx("forge"), "t", lendChild, "", "forge", lendTarget)
	if err != nil || !found || res.Value != "parent-token" {
		t.Fatalf("ResolveFor = %q found=%v err=%v, want the parent's token", res.Value, found, err)
	}
	if res.Scope != "agent" || res.ScopeID != lendParent {
		t.Errorf("resolved from %s/%s, want agent/%s", res.Scope, res.ScopeID, lendParent)
	}
	evs := rec.all()
	if len(evs) != 1 {
		t.Fatalf("audit events = %d, want 1", len(evs))
	}
	ev := evs[0]
	if ev.Action != "credential_lent_use" || ev.CredentialAgent != lendParent || ev.CredentialDelegatedTo != lendChild ||
		ev.TargetName != "forge" || ev.CredentialReason != "used" || ev.CredentialRunID != "run-child" {
		t.Errorf("audit event = %+v, want a use of %s's forge by %s", ev, lendParent, lendChild)
	}
}

func TestLend_ChildsOwnCredentialStillWins(t *testing.T) {
	e, _ := lendEngine(t)
	if _, err := e.PutInline(context.Background(), Identity{TenantID: "t", Scope: "agent", ScopeID: lendChild, Name: "forge"}, "child-token", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	res, _, err := e.ResolveFor(childCtx("forge"), "t", lendChild, "", "forge", lendTarget)
	if err != nil || res.Value != "child-token" {
		t.Errorf("ResolveFor = %q err=%v, want the child's own token", res.Value, err)
	}
}

// Every case outside a recorded lend resolves exactly as before: from the
// tenant.
func TestLend_UnlentCasesResolveAsToday(t *testing.T) {
	e, rec := lendEngine(t)
	personsRun := netguard.WithPinnable(runident.With(context.Background(), runident.Identity{
		TenantID: "t", UserID: "ana",
		CredentialLend: &runident.CredentialLend{Parent: lendParent, Child: lendChild, Names: []string{"forge"}},
	}))
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		agent  string
		userID string
	}{
		{"a run that was lent nothing (an existing webhook setup)", childCtx(), lendChild, ""},
		{"a name not in the record", childCtx("other"), lendChild, ""},
		{"an agent the record does not name", childCtx("forge"), "x/someone-else", ""},
		{"a person's run", personsRun, lendChild, ""},
		{"a tenant-scope lookup (no agent)", childCtx("forge"), "", ""},
		{"a lookup that passes a user", childCtx("forge"), lendChild, "ana"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, found, err := e.ResolveFor(tc.ctx, "t", tc.agent, tc.userID, "forge", lendTarget)
			if err != nil || !found || res.Value != "tenant-token" {
				t.Errorf("ResolveFor = %q found=%v err=%v, want the tenant's token as before", res.Value, found, err)
			}
		})
	}
	if n := len(rec.all()); n != 0 {
		t.Errorf("audit events = %d, want none: nothing was lent", n)
	}
}

// memberStoresParentForge stores the parent's forge as a member who holds the
// parent does, lent to the child.
func memberStoresParentForge(t *testing.T, e *Engine) {
	t.Helper()
	lendTo := []string{lendChild}
	if _, err := e.PutInlineUnplaced(context.Background(), parentForge(), "member-token", nil, nil, nil, &lendTo, &Writer{TenantID: "t", Subject: "alice"}); err != nil {
		t.Fatal(err)
	}
}

// A recorded lend that can no longer be used is refused, never taken from
// the tenant.
func TestLend_UnusableRecordedLendIsRefusedNotTakenFromTheTenant(t *testing.T) {
	cases := []struct {
		name      string
		breakLend func(t *testing.T, e *Engine)
		want      error
	}{
		{"the parent's credential was deleted", func(t *testing.T, e *Engine) {
			if _, _, err := e.Delete(context.Background(), parentForge()); err != nil {
				t.Fatal(err)
			}
		}, ErrLendUnavailable},
		{"it no longer lends to the child", func(t *testing.T, e *Engine) {
			if _, err := e.SetLendTo(context.Background(), parentForge(), []string{"x/another"}, "", nil); err != nil {
				t.Fatal(err)
			}
		}, ErrLendUnavailable},
		{"it lends to no one", func(t *testing.T, e *Engine) {
			if _, err := e.SetLendTo(context.Background(), parentForge(), nil, "", nil); err != nil {
				t.Fatal(err)
			}
		}, ErrLendUnavailable},
		{"it expired", func(t *testing.T, e *Engine) {
			future := time.Now().Add(time.Hour)
			if _, err := e.PutInline(context.Background(), parentForge(), "parent-token-2", &future, nil, nil); err != nil {
				t.Fatal(err)
			}
			e.now = func() time.Time { return future.Add(time.Second) }
		}, ErrExpired},
		{"a member who no longer holds the parent stored it", func(t *testing.T, e *Engine) {
			memberStoresParentForge(t, e)
			e.SetHoldsAgent(func(context.Context, string, string, Writer) (bool, error) { return false, nil })
		}, ErrFormerHolder},
		{"a member stored it and who holds the parent cannot be read", func(t *testing.T, e *Engine) {
			memberStoresParentForge(t, e)
			e.SetHoldsAgent(func(context.Context, string, string, Writer) (bool, error) { return false, errors.New("store down") })
		}, ErrHolderUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, rec := lendEngine(t)
			tc.breakLend(t, e)
			res, found, err := e.ResolveFor(childCtx("forge"), "t", lendChild, "", "forge", lendTarget)
			if !errors.Is(err, tc.want) {
				t.Errorf("ResolveFor err = %v, want %v", err, tc.want)
			}
			if !HeldButUnusable(err) {
				t.Errorf("HeldButUnusable(%v) = false: a caller would fall back", err)
			}
			if res.Value != "" || found {
				t.Errorf("ResolveFor handed out %q (found=%v), want nothing", res.Value, found)
			}
			if out, _, serr := e.Substitute(childCtx("forge"), "t", lendChild, "", "Bearer $cred:forge", lendTarget, nil); serr == nil {
				t.Errorf("Substitute = %q, want refused", out)
			}
			if _, herr := e.HasKey(childCtx("forge"), "t", lendChild, "", "forge"); !HeldButUnusable(herr) {
				t.Errorf("HasKey err = %v, want held but unusable", herr)
			}
			evs := rec.all()
			if len(evs) == 0 || evs[0].CredentialReason != "refused" || evs[0].CredentialDelegatedTo != lendChild {
				t.Errorf("audit = %+v, want a refused use by %s", evs, lendChild)
			}
		})
	}
}

// The parent credential's allowed_urls apply to the child unchanged, and a
// refusal there does not fall to the tenant's unrestricted credential.
func TestLend_AllowedURLsStillApply(t *testing.T) {
	e, _ := lendEngine(t)
	res, _, err := e.ResolveFor(childCtx("forge"), "t", lendChild, "", "forge", "https://elsewhere.example.org/")
	if !errors.Is(err, ErrURLNotAllowed) || res.Value != "" {
		t.Errorf("ResolveFor to an uncovered URL = %q err=%v, want ErrURLNotAllowed", res.Value, err)
	}
}

// lend_to is read at each use: removing the child takes effect on its next
// lookup, and a lend added after the child started does not reach it.
func TestLend_RemovingTheChildTakesEffectOnItsNextUse(t *testing.T) {
	e, _ := lendEngine(t)
	ctx := childCtx("forge")
	if res, _, err := e.ResolveFor(ctx, "t", lendChild, "", "forge", lendTarget); err != nil || res.Value != "parent-token" {
		t.Fatalf("first use = %q err=%v", res.Value, err)
	}
	if _, err := e.SetLendTo(context.Background(), parentForge(), []string{}, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.ResolveFor(ctx, "t", lendChild, "", "forge", lendTarget); !errors.Is(err, ErrLendUnavailable) {
		t.Errorf("use after removal: err = %v, want ErrLendUnavailable", err)
	}

	// A lend added later reaches only a child that records it at its start.
	other := Identity{TenantID: "t", Scope: "agent", ScopeID: lendParent, Name: "late"}
	allowed := normAllowed(t, e)
	lendTo := []string{lendChild}
	if _, err := e.PutInlineLendTo(context.Background(), other, "late-token", nil, &allowed, nil, &lendTo); err != nil {
		t.Fatal(err)
	}
	if res, found, err := e.ResolveFor(ctx, "t", lendChild, "", "late", lendTarget); found || res.Value != "" || err != nil {
		t.Errorf("a lend added after the start = %q found=%v err=%v, want not found", res.Value, found, err)
	}
}

func TestLend_LentToListsTheNamesThatNameTheChild(t *testing.T) {
	e, _ := lendEngine(t)
	ctx := context.Background()
	allowed := normAllowed(t, e)
	glob := []string{"x/*", "-x/blocked"}
	if _, err := e.PutInlineLendTo(ctx, Identity{TenantID: "t", Scope: "agent", ScopeID: lendParent, Name: "aaa"}, "v", nil, &allowed, nil, &glob); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutInline(ctx, Identity{TenantID: "t", Scope: "agent", ScopeID: lendParent, Name: "unlent"}, "v", nil, &allowed, nil); err != nil {
		t.Fatal(err)
	}
	got, err := e.LentTo(ctx, "t", lendParent, lendChild)
	if err != nil || !reflect.DeepEqual(got, []string{"aaa", "forge"}) {
		t.Errorf("LentTo(child) = %v err=%v, want [aaa forge]", got, err)
	}
	if got, _ := e.LentTo(ctx, "t", lendParent, "x/blocked"); got != nil {
		t.Errorf("LentTo(a denied child) = %v, want none", got)
	}
	if got, _ := e.LentTo(ctx, "t", lendParent, "y/other"); got != nil {
		t.Errorf("LentTo(an unlisted child) = %v, want none", got)
	}
}

// SetLendTo changes lend_to and nothing else, only for whoever may write the
// row: the agent for its own credential, the placer for a placed one.
func TestLend_SetLendToHasTheWritersAuthorityAndTouchesNothingElse(t *testing.T) {
	e := newEngine(t, testKey(1))
	ctx := netguard.WithPinnable(context.Background())
	id := parentForge()
	expires := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	allowed := normAllowed(t, e)
	user := "bot"
	if _, err := e.PlaceInline(ctx, id, "placed-token", &expires, &allowed, &user, "ops"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SetLendTo(ctx, id, []string{lendChild}, "", nil); !errors.Is(err, ErrLendToNotOwner) {
		t.Errorf("the agent's SetLendTo on a placed credential: err = %v, want ErrLendToNotOwner", err)
	}
	if _, err := e.SetLendTo(ctx, id, []string{lendChild}, "other-ops", nil); !errors.Is(err, ErrLendToNotOwner) {
		t.Errorf("another placer's SetLendTo: err = %v, want ErrLendToNotOwner", err)
	}
	m, err := e.SetLendTo(ctx, id, []string{lendChild}, "ops", nil)
	if err != nil {
		t.Fatalf("the placer's SetLendTo: %v", err)
	}
	if !reflect.DeepEqual(m.LendTo, []string{lendChild}) || m.PlacedBy != "ops" || m.Username != "bot" ||
		m.ExpiresAt == nil || !m.ExpiresAt.Equal(expires) || m.AllowedURLs == nil || !reflect.DeepEqual(*m.AllowedURLs, allowed) {
		t.Errorf("after SetLendTo: %+v", m)
	}
	res, _, err := e.ResolveFor(ctx, "t", lendParent, "", "forge", lendTarget)
	if err != nil || res.Value != "placed-token" {
		t.Errorf("the value after SetLendTo = %q err=%v, want it untouched", res.Value, err)
	}
	if _, err := e.SetLendTo(ctx, Identity{TenantID: "t", Scope: "tenant", Name: "forge"}, []string{lendChild}, "", nil); !errors.Is(err, ErrLendToScope) {
		t.Errorf("SetLendTo on a tenant credential: err = %v, want ErrLendToScope", err)
	}

	// The agent's own credential: the agent sets it, a placer may not.
	own := Identity{TenantID: "t", Scope: "agent", ScopeID: lendParent, Name: "own"}
	if _, err := e.PutInline(ctx, own, "own-token", nil, &allowed, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SetLendTo(ctx, own, []string{lendChild}, "ops", nil); !errors.Is(err, ErrLendToNotOwner) {
		t.Errorf("a placer's SetLendTo on the agent's own credential: err = %v, want ErrLendToNotOwner", err)
	}
	if _, err := e.SetLendTo(ctx, own, []string{lendChild}, "", nil); err != nil {
		t.Errorf("the agent's SetLendTo on its own credential: %v", err)
	}
}

// A rotation by the same writer keeps lend_to; the agent's own write over a
// placed credential drops the placer's lend.
func TestLend_RotationKeepsLendToAndATakeoverDropsIt(t *testing.T) {
	e, _ := lendEngine(t)
	ctx := context.Background()
	m, err := e.PutInline(ctx, parentForge(), "parent-token-2", nil, nil, nil)
	if err != nil || !reflect.DeepEqual(m.LendTo, []string{lendChild}) {
		t.Errorf("rotation: lend_to = %v err=%v, want kept", m.LendTo, err)
	}

	placed := Identity{TenantID: "t", Scope: "agent", ScopeID: lendParent, Name: "placed"}
	allowed := normAllowed(t, e)
	lendTo := []string{lendChild}
	if _, err := e.PlaceInlineLendTo(ctx, placed, "v", nil, &allowed, nil, "ops", &lendTo); err != nil {
		t.Fatal(err)
	}
	if m, _ := e.PlaceInline(ctx, placed, "v2", nil, &allowed, nil, "ops"); !reflect.DeepEqual(m.LendTo, lendTo) {
		t.Errorf("the placer's rotation: lend_to = %v, want kept", m.LendTo)
	}
	if m, _ := e.PutInline(ctx, placed, "own", nil, &allowed, nil); m.LendTo != nil || m.PlacedBy != "" {
		t.Errorf("the agent's takeover: lend_to = %v placed_by=%q, want the placer's lend dropped", m.LendTo, m.PlacedBy)
	}
}

func TestLend_NormalizeLendToRefusesBadEntriesAndOtherScopes(t *testing.T) {
	ok := []string{"x/reviewer", " x/reviewer ", "x/review/**", "-x/blocked"}
	got, err := NormalizeLendTo("agent", &ok)
	if err != nil || !reflect.DeepEqual(*got, []string{"x/reviewer", "x/review/**", "-x/blocked"}) {
		t.Errorf("NormalizeLendTo = %v err=%v", got, err)
	}
	for _, bad := range [][]string{{""}, {"x//y"}, {"x/../y"}, {"x y"}, {"-"}} {
		if _, err := NormalizeLendTo("agent", &bad); err == nil {
			t.Errorf("NormalizeLendTo(%q) accepted", bad)
		}
	}
	one := []string{"x/reviewer"}
	for _, scope := range []string{"tenant", "user"} {
		if _, err := NormalizeLendTo(scope, &one); !errors.Is(err, ErrLendToScope) {
			t.Errorf("NormalizeLendTo in %s scope: err = %v, want ErrLendToScope", scope, err)
		}
	}
	if got, err := NormalizeLendTo("agent", nil); got != nil || err != nil {
		t.Errorf("NormalizeLendTo(nil) = %v, %v; want nil, nil", got, err)
	}
}

func normAllowed(t *testing.T, e *Engine) []string {
	t.Helper()
	in := []string{"https://git.example.com/"}
	out, err := e.NormalizeAllowedURLs(&in)
	if err != nil {
		t.Fatal(err)
	}
	return *out
}

// Key material is never lent (lend_to is refused on keys), and a recorded
// lent name used as key material is refused rather than taken from the
// tenant's credential of that name. The child's own still resolves.
func TestLend_KeyMaterialForARecordedLentNameIsRefusedNotTakenFromTheTenant(t *testing.T) {
	e, _ := lendEngine(t)
	all := Scopes{Agent: true, User: true, Tenant: true}
	res, found, err := e.ResolveKeyMaterial(childCtx("forge"), "t", lendChild, "", "forge", all)
	if !errors.Is(err, ErrLendUnavailable) || res.Value != "" {
		t.Errorf("ResolveKeyMaterial = %q found=%v err=%v, want ErrLendUnavailable", res.Value, found, err)
	}
	if !HeldButUnusable(err) {
		t.Errorf("HeldButUnusable(%v) = false", err)
	}
	// A run lent nothing resolves the tenant's as before.
	if res, _, err := e.ResolveKeyMaterial(childCtx(), "t", lendChild, "", "forge", all); err != nil || res.Value != "tenant-token" {
		t.Errorf("unlent ResolveKeyMaterial = %q err=%v, want the tenant's", res.Value, err)
	}
	// The child's own credential of the name still wins.
	if _, err := e.PutInline(context.Background(), Identity{TenantID: "t", Scope: "agent", ScopeID: lendChild, Name: "forge"}, "child-token", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.ResolveKeyMaterial(childCtx("forge"), "t", lendChild, "", "forge", Scopes{Agent: true}); err != nil {
		t.Errorf("the child's own key material: %v", err)
	}
}

// RFC IK Q3: the lend is used only in a run with no person behind it. A
// person's run whose user scope was withheld later resolves as today, even
// carrying a record.
func TestLend_APersonsRunWithTheWithheldLatchResolvesAsToday(t *testing.T) {
	e, _ := lendEngine(t)
	latch := &atomic.Bool{}
	latch.Store(true)
	ctx := netguard.WithPinnable(runident.With(context.Background(), runident.Identity{
		TenantID: "t", UserID: "ana", UserScopeWithheld: latch,
		CredentialLend: &runident.CredentialLend{Parent: lendParent, Child: lendChild, Names: []string{"forge"}},
	}))
	res, _, err := e.ResolveFor(ctx, "t", lendChild, "", "forge", lendTarget)
	if err != nil || res.Value != "tenant-token" {
		t.Errorf("ResolveFor = %q err=%v, want the tenant's as today", res.Value, err)
	}
}

// parentFaultStore fails every read of the lending parent's agent scope, as a
// store that cannot be read would.
type parentFaultStore struct{ Store }

func (s parentFaultStore) CredentialDefGet(ctx context.Context, tenantID, scope, scopeID, name string) (credentialdef.Row, error) {
	if scope == "agent" && scopeID == lendParent {
		return credentialdef.Row{}, errors.New("injected store fault")
	}
	return s.Store.CredentialDefGet(ctx, tenantID, scope, scopeID, name)
}

// A store fault while reading a recorded lent name is a refusal the run
// holds (HeldButUnusable), never a miss: a miss lets the provider-key
// binding fall back to the operator's key.
func TestLend_AStoreFaultOnALentNameIsHeldButUnusable(t *testing.T) {
	e, _ := lendEngine(t)
	faulty := NewEngine(parentFaultStore{e.store}, e.sealer)
	_, found, err := faulty.Resolve(childCtx("forge"), "t", lendChild, "", "forge")
	if err == nil || !HeldButUnusable(err) || !errors.Is(err, ErrLendUnavailable) {
		t.Errorf("Resolve err = %v (found=%v), want a held-but-unusable refusal", err, found)
	}
	if _, herr := faulty.HasKey(childCtx("forge"), "t", lendChild, "", "forge"); !HeldButUnusable(herr) {
		t.Errorf("HasKey err = %v, want held but unusable", herr)
	}
}

// The child of a person's run whose scope was withheld has
// CredentialsNoUserScope set but is no trigger's tree (LendEligible false):
// even carrying a record, it resolves as today.
func TestLend_ARunWithNoUserScopeButNotATriggersTreeResolvesAsToday(t *testing.T) {
	e, _ := lendEngine(t)
	ctx := netguard.WithPinnable(runident.With(context.Background(), runident.Identity{
		TenantID: "t", UserID: "ana", CredentialsNoUserScope: true,
		CredentialLend: &runident.CredentialLend{Parent: lendParent, Child: lendChild, Names: []string{"forge"}},
	}))
	res, _, err := e.ResolveFor(ctx, "t", lendChild, "", "forge", lendTarget)
	if err != nil || res.Value != "tenant-token" {
		t.Errorf("ResolveFor = %q err=%v, want the tenant's as today", res.Value, err)
	}
}
