package builtin

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A git source asks the caller's access-control rules on the remote, as the
// Git tool and a git workspace do (RFC FY Part E): fetch of git:<host>/<path>.
// Without it a caller denied a repository could read it through a volume.

// gitSourceRules compiles rules bound tenant-wide, as the run's caller's set.
func gitSourceRules(t *testing.T, rules ...authz.Rule) *authz.Effective {
	t.Helper()
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "tnt", ID: "u"},
		Bindings: []authz.Binding{{ACL: "git", SubjectKind: authz.SubjectTenant}},
		ACLs:     map[string]authz.ACLVersion{"git": {ACL: authz.ACL{Name: "git", Rules: rules}}}, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return eff
}

func fetchDeny(resource string) authz.Rule {
	return authz.Rule{Effect: authz.Deny, Actions: []string{"fetch"}, Resources: []string{resource}}
}

func TestVolumeDefGitSource_ACallerDeniedTheRepositoryCannotCreateIt(t *testing.T) {
	f := newGitSourceFixture(t, true)
	ref := f.credential(t, "repo", gitTestToken, &[]string{f.repo.URL})
	u, err := url.Parse(f.repo.URL)
	if err != nil {
		t.Fatal(err)
	}
	host := strings.ToLower(u.Host)
	deny := gitSourceRules(t, fetchDeny("git:"+host+"/acme/*"))

	// The set reaches the tool two ways: the run's own (RunPolicy.ACL) and,
	// for a run that carries none, the principal that started it.
	base := authz.WithMode(f.ctx, authz.ModeCompat)
	byPolicy := tools.UpdateRunPolicy(base, func(rp *tools.RunPolicy) { rp.ACL = deny })
	byPrincipal := auth.WithPrincipal(base, auth.Principal{TenantID: "tnt", Subject: "u", Effective: deny})
	for _, c := range []struct {
		name, vol string
		ctx       context.Context
		url       string
	}{
		{"the run's set", "by-policy", byPolicy, f.repo.URL},
		{"the caller's principal", "by-principal", byPrincipal, f.repo.URL},
		// Another spelling of the denied repository is the same resource.
		{"a case variant", "case-variant", byPolicy, "https://" + u.Host + "/ACME/App.GIT"},
	} {
		before := f.repo.Requests.Load()
		registered := len(f.registered)
		_, res := f.create(t, c.ctx, c.vol, map[string]any{"url": c.url, "commit": f.repo.Head, "credential": ref}, nil)
		if !res.IsError || !strings.Contains(res.Text, "acl_denied") {
			t.Errorf("%s: %q, want acl_denied", c.name, res.Text)
		}
		if want := "do not allow fetch of " + host + "/acme/app"; !strings.Contains(res.Text, want) {
			t.Errorf("%s: %q, want it to name %q", c.name, res.Text, want)
		}
		if strings.Contains(res.Text, gitTestToken) {
			t.Errorf("%s: the refusal carries the token", c.name)
		}
		if n := f.repo.Requests.Load() - before; n != 0 {
			t.Errorf("%s: %d request(s) reached the server", c.name, n)
		}
		if len(f.registered) != registered {
			t.Errorf("%s: the credential was resolved for a refused repository", c.name)
		}
		f.assertNothingLeft(t, c.vol)
	}

	// A dot segment names the denied repository another way: refused before
	// the rules are asked, never let through.
	before := f.repo.Requests.Load()
	_, res := f.create(t, byPolicy, "dot-segment", map[string]any{"url": "https://" + u.Host + "/other/../acme/app.git", "commit": f.repo.Head}, nil)
	if !res.IsError || !strings.Contains(res.Text, "invalid_request") {
		t.Errorf("a dot-segment spelling: %q, want invalid_request", res.Text)
	}
	if n := f.repo.Requests.Load() - before; n != 0 {
		t.Errorf("a dot-segment spelling: %d request(s) reached the server", n)
	}
	f.assertNothingLeft(t, "dot-segment")
}

func TestVolumeDefGitSource_ACallerTheRulesAllowCreatesIt(t *testing.T) {
	t.Parallel()
	f := newGitSourceFixture(t, true)
	ref := f.credential(t, "repo", gitTestToken, &[]string{f.repo.URL})
	u, _ := url.Parse(f.repo.URL)
	host := strings.ToLower(u.Host)
	for i, eff := range []*authz.Effective{
		// A deny on another repository does not reach this one.
		gitSourceRules(t, fetchDeny("git:"+host+"/other/*")),
		// An allow of the repository.
		gitSourceRules(t, authz.Rule{Effect: authz.Allow, Actions: []string{"fetch"}, Resources: []string{"git:" + host + "/acme/*"}}),
	} {
		name := []string{"other-denied", "allowed"}[i]
		ctx := tools.UpdateRunPolicy(authz.WithMode(f.ctx, authz.ModeCompat), func(rp *tools.RunPolicy) { rp.ACL = eff })
		if _, res := f.create(t, ctx, name, map[string]any{"url": f.repo.URL, "commit": f.repo.Head, "credential": ref}, nil); res.IsError {
			t.Errorf("%s: %s", name, res.Text)
		}
	}
}

// With no rules on the caller (open mode, or a trigger's run with no owner)
// nothing is asked, as for the Git tool.
func TestVolumeDefGitSource_NoRulesOnTheCallerAskNothing(t *testing.T) {
	f := newGitSourceFixture(t, false)
	if tools.CallerACL(f.ctx) != nil {
		t.Fatal("the fixture's run carries a rule set")
	}
	if _, res := f.create(t, f.ctx, "pub", map[string]any{"url": f.repo.URL, "commit": f.repo.Head}, nil); res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
}

// Off-run (the HTTP, gRPC and MCP volumedef surfaces) a git source cannot
// reach the access-control rule at all: those surfaces stamp
// volume_def_scopes ["any"], which does not include source:git, and carry no
// run to fill a volume in. This pins that posture: the scope gate refuses
// the create before any credential or request, whatever the caller's rules.
// The rule itself is proved in a run by the tests above.
func TestVolumeDefGitSource_OffRunCreateIsRefusedByTheScopeGateBeforeAnyFetch(t *testing.T) {
	f := newGitSourceFixture(t, false)
	// The off-run surfaces' ctx: the tenant, no run, and the "any" scope
	// every off-run VolumeDef surface stamps.
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{TenantID: "tnt"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.VolumeDef = tools.VolumeDefPolicyValue{Scopes: []string{"any"}} })
	before := f.repo.Requests.Load()
	_, res := f.create(t, ctx, "repo", map[string]any{"url": f.repo.URL, "commit": f.repo.Head}, nil)
	if !res.IsError || !strings.Contains(res.Text, GitSourceScope) {
		t.Errorf("off-run create from a git source: %q, want the %s scope refusal", res.Text, GitSourceScope)
	}
	if n := f.repo.Requests.Load() - before; n != 0 {
		t.Errorf("%d request(s) reached the server", n)
	}
}
