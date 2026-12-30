package http

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/authgate"
	"github.com/denn-gubsky/loomcycle/internal/authgate/oidc/oidctest"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC JK: one gate that sends people to several tenants.

func severalTenants() config.AuthIdentityMap {
	nu := config.AuthNewUser{AccessMode: "isolated", Groups: []string{}, Status: "active"}
	return config.AuthIdentityMap{Tenants: []string{"staff", "cust-a", "cust-b", "lobby"}, SubjectClaim: "sub", NewUser: nu, Invitations: true,
		Rules: []config.AuthTenantRule{{Claim: "hd", Equals: "corp.example", Tenant: "staff", Provision: config.ProvisionAuto,
			NewUser: config.AuthNewUser{AccessMode: "tenant", Groups: []string{}, Status: "active"}}}}
}

type tenantsFixture struct {
	t    *testing.T
	s    *Server
	st   store.Store
	g    config.AuthGate
	sink *captureSink
}

func newTenantsFixture(t *testing.T, m config.AuthIdentityMap) *tenantsFixture {
	t.Helper()
	s, st := tokenAuthServer(t, "legacy")
	f := &tenantsFixture{t: t, s: s, st: st, sink: &captureSink{}}
	s.SetTokenAudit(f.sink)
	f.g = config.AuthGate{Name: "google", Kind: "oidc", Label: "google", Identity: &m,
		OIDC: &config.AuthOIDCGate{Preset: config.OIDCPresetGoogle, Issuer: config.GoogleIssuer, AnyAccount: true}}
	return f
}

func googleAccount(sub, email, hd string) authgate.Assertion {
	claims := map[string]any{"email_verified": true}
	if hd != "" {
		claims["hd"] = hd
	}
	a := assertion(sub, claims)
	a.Issuer, a.Email = config.GoogleIssuer, email
	return a
}

var (
	staffAccount = googleAccount("s-1", "ann@corp.example", "corp.example")
	otherAccount = googleAccount("o-1", "bob@gmail.com", "")
)

func (f *tenantsFixture) user(tenant, subject string) {
	f.t.Helper()
	if err := f.st.UserCreate(context.Background(), store.UserRow{TenantID: tenant, Subject: subject, AccessMode: "isolated", Status: "active"}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *tenantsFixture) invite(tenant, subject, email string) {
	f.t.Helper()
	f.user(tenant, subject)
	now := time.Now().UTC()
	if err := f.st.GateInvitationCreate(context.Background(), store.GateInvitationNew{Invitation: store.GateInvitationRow{
		ID: "giv-" + tenant, TenantID: tenant, Gate: "google", Issuer: config.GoogleIssuer, EmailNorm: email, Subject: subject,
		CreatedAt: now, ExpiresAt: now.Add(time.Hour)}}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *tenantsFixture) link(tenant, subject, landedBy string, a authgate.Assertion) {
	f.t.Helper()
	f.user(tenant, subject)
	if err := f.st.UserIdentityCreate(context.Background(), store.UserIdentityRow{TenantID: tenant, Subject: subject, Gate: "google",
		Issuer: a.Issuer, ExternalSubject: a.Subject, LandedBy: landedBy}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *tenantsFixture) unlink(tenant, subject string) {
	f.t.Helper()
	if _, ok, err := f.st.UserIdentityUnlink(context.Background(), tenant, subject, "google", true, time.Now().UTC()); err != nil || !ok {
		f.t.Fatalf("unlink = %v, %v", ok, err)
	}
}

func (f *tenantsFixture) signIn(a authgate.Assertion) (identityLogin, error) {
	return f.s.provisionOrRefuse(context.Background(), f.g, a, "")
}

func (f *tenantsFixture) lands(a authgate.Assertion, tenant, subject, by string) identityLogin {
	f.t.Helper()
	out, err := f.signIn(a)
	if err != nil || out.TenantID != tenant || out.Subject != subject || out.LandedBy != by {
		f.t.Fatalf("sign-in = %+v, %v; want %s in %s by %s", out, err, subject, tenant, by)
	}
	return out
}

// refused wants the plain refusal, and its record in tenant's stream ("" is
// the admin's alone).
func (f *tenantsFixture) refused(a authgate.Assertion, tenant, reason string) {
	f.t.Helper()
	out, err := f.signIn(a)
	if !errors.Is(err, errIdentityRefused) {
		f.t.Fatalf("sign-in = %+v, %v; want refused", out, err)
	}
	f.sink.mu.Lock()
	defer f.sink.mu.Unlock()
	ev := f.sink.evs[len(f.sink.evs)-1]
	if ev.Action != "auth_login_failed" || ev.TargetTenant != tenant || !strings.Contains(ev.AuthReason, reason) {
		f.t.Fatalf("record = %+v; want a refusal in %q naming %q", ev, tenant, reason)
	}
}

func (f *tenantsFixture) landedBy(a authgate.Assertion) string {
	f.t.Helper()
	row, err := f.st.UserIdentityGet(context.Background(), "google", a.Issuer, a.Subject)
	if err != nil {
		f.t.Fatal(err)
	}
	return row.LandedBy
}

func (f *tenantsFixture) noUser(tenant, subject string) {
	f.t.Helper()
	if u, err := f.st.UserGet(context.Background(), tenant, subject); !isNotFound(err) {
		f.t.Errorf("user %s in %s = %+v, %v; want none", subject, tenant, u, err)
	}
}

func TestSeveralTenants_EachStepAlone(t *testing.T) {
	t.Run("claim", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		if out := f.lands(staffAccount, "staff", "google:s-1", "claim:1"); !out.Created || out.Pending {
			t.Errorf("first sign-in = %+v, want a new active user", out)
		}
		if u, _ := f.st.UserGet(context.Background(), "staff", "google:s-1"); u.AccessMode != "tenant" {
			t.Errorf("access mode = %q, want the rule's", u.AccessMode)
		}
		if got := f.landedBy(staffAccount); got != store.IdentityLandedByClaim {
			t.Errorf("landed_by = %q", got)
		}
		f.lands(staffAccount, "staff", "google:s-1", "claim:1")
	})
	t.Run("link", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		f.link("cust-a", "bob", "", otherAccount)
		f.lands(otherAccount, "cust-a", "bob", "link")
	})
	t.Run("invitation", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		f.invite("cust-b", "bob", "bob@gmail.com")
		f.lands(otherAccount, "cust-b", "bob", "invitation")
		if got := f.landedBy(otherAccount); got != store.IdentityLandedByInvitation {
			t.Errorf("landed_by = %q", got)
		}
		f.lands(otherAccount, "cust-b", "bob", "link")
	})
	t.Run("otherwise refuse", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		f.refused(otherAccount, "", "no rule, link or invitation")
	})
	t.Run("otherwise a tenant", func(t *testing.T) {
		m := severalTenants()
		m.OtherwiseTenant = "lobby"
		f := newTenantsFixture(t, m)
		if out := f.lands(otherAccount, "lobby", "google:o-1", "otherwise"); !out.Pending {
			t.Errorf("sign-in = %+v, want pending although new users are active", out)
		}
		if out := f.lands(otherAccount, "lobby", "google:o-1", "link"); !out.Pending {
			t.Errorf("second sign-in = %+v, want still pending", out)
		}
	})
}

// Two steps could apply; the earlier decides.
func TestSeveralTenants_TheEarlierStepDecides(t *testing.T) {
	t.Run("claim before a link elsewhere", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		f.link("cust-a", "ann", store.IdentityLandedByInvitation, staffAccount)
		f.refused(staffAccount, "staff", "outside the gate's tenants")
	})
	t.Run("claim before an invitation elsewhere", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		f.invite("cust-a", "victim", "ann@corp.example")
		f.lands(staffAccount, "staff", "google:s-1", "claim:1")
	})
	t.Run("an invitation elsewhere does not lift a known-only rule", func(t *testing.T) {
		m := severalTenants()
		m.Rules[0].Provision = config.ProvisionKnown
		f := newTenantsFixture(t, m)
		f.invite("cust-a", "victim", "ann@corp.example")
		f.refused(staffAccount, "staff", "unknown user")
	})
	t.Run("the rule's own invitation is redeemed", func(t *testing.T) {
		m := severalTenants()
		m.Rules[0].Provision = config.ProvisionKnown
		f := newTenantsFixture(t, m)
		f.invite("staff", "ann", "ann@corp.example")
		f.lands(staffAccount, "staff", "ann", "invitation")
		// The account is still the organisation's: it leaves with the claim.
		f.refused(googleAccount("s-1", "ann@gmail.com", ""), "staff", "no claim rule names")
	})
	t.Run("link before an invitation", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		f.link("cust-a", "bob", "", otherAccount)
		f.invite("cust-b", "bob-b", "bob@gmail.com")
		f.lands(otherAccount, "cust-a", "bob", "link")
	})
	t.Run("link before otherwise", func(t *testing.T) {
		m := severalTenants()
		m.OtherwiseTenant = "lobby"
		f := newTenantsFixture(t, m)
		f.link("cust-a", "bob", "", otherAccount)
		f.lands(otherAccount, "cust-a", "bob", "link")
	})
	t.Run("invitation before otherwise", func(t *testing.T) {
		m := severalTenants()
		m.OtherwiseTenant = "lobby"
		f := newTenantsFixture(t, m)
		// Even where the last rule would find a user registered beforehand.
		f.user("lobby", "google:o-1")
		f.invite("cust-b", "bob", "bob@gmail.com")
		f.lands(otherAccount, "cust-b", "bob", "invitation")
	})
	t.Run("the first of two rules", func(t *testing.T) {
		m := severalTenants()
		m.Rules = append(m.Rules, config.AuthTenantRule{Claim: "tier", Equals: "gold", Tenant: "cust-a", Provision: config.ProvisionAuto, NewUser: m.NewUser})
		f := newTenantsFixture(t, m)
		both := googleAccount("s-1", "ann@corp.example", "corp.example")
		both.Claims["tier"] = "gold"
		f.lands(both, "staff", "google:s-1", "claim:1")
		second := googleAccount("o-2", "eve@gmail.com", "")
		second.Claims["tier"] = "gold"
		f.lands(second, "cust-a", "google:o-2", "claim:2")
	})
}

// The address alone says nothing: only the signed claim makes a staff member.
func TestSeveralTenants_AnAddressIsNotTheClaim(t *testing.T) {
	f := newTenantsFixture(t, severalTenants())
	for _, hd := range []string{"", "Corp.example", "corp.example.evil", "other.example"} {
		f.refused(googleAccount("x-1", "ann@corp.example", hd), "", "no rule, link or invitation")
	}
}

func TestSeveralTenants_TheConfigEndsAWayIn(t *testing.T) {
	t.Run("the claim rule is gone", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		f.lands(staffAccount, "staff", "google:s-1", "claim:1")
		f.g.Identity.Rules = nil
		f.refused(staffAccount, "staff", "no claim rule names")
	})
	t.Run("the account left the organisation", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		f.lands(staffAccount, "staff", "google:s-1", "claim:1")
		f.refused(googleAccount("s-1", "ann@gmail.com", ""), "staff", "no claim rule names")
	})
	t.Run("the tenant is gone", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		f.link("cust-a", "bob", store.IdentityLandedByInvitation, otherAccount)
		f.lands(otherAccount, "cust-a", "bob", "link")
		f.g.Identity.Tenants = []string{"staff", "cust-b"}
		f.refused(otherAccount, "cust-a", "not one of the gate's")
	})
	t.Run("an invitation into a tenant that is gone", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		f.invite("cust-a", "bob", "bob@gmail.com")
		f.g.Identity.Tenants = []string{"staff", "cust-b"}
		f.refused(otherAccount, "", "no rule, link or invitation")
	})
}

func TestSeveralTenants_AnUnlinkedAccount(t *testing.T) {
	t.Run("in the rule's tenant", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		f.lands(staffAccount, "staff", "google:s-1", "claim:1")
		f.unlink("staff", "google:s-1")
		f.refused(staffAccount, "staff", "unlinked")
	})
	t.Run("is not a new person to the last rule", func(t *testing.T) {
		m := severalTenants()
		m.OtherwiseTenant = "lobby"
		f := newTenantsFixture(t, m)
		f.link("cust-a", "bob", "", otherAccount)
		f.unlink("cust-a", "bob")
		f.refused(otherAccount, "cust-a", "unlinked")
		f.noUser("lobby", "google:o-1")
	})
	t.Run("may be invited into another tenant", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		f.link("cust-a", "bob", "", otherAccount)
		f.unlink("cust-a", "bob")
		f.invite("cust-b", "bob-b", "bob@gmail.com")
		f.lands(otherAccount, "cust-b", "bob-b", "invitation")
	})
}

// A link the claim rule owns ends with the claim, whatever made the link, and
// however it was taken away and brought back.
func TestSeveralTenants_ALinkDoesNotOutliveItsClaim(t *testing.T) {
	left := googleAccount("s-1", "ann@gmail.com", "")
	ctx := context.Background()
	for _, made := range []string{"", store.IdentityLandedByInvitation, store.IdentityLandedByPerson, store.IdentityLandedByOperator} {
		t.Run("made by "+made+" before the rule matched", func(t *testing.T) {
			f := newTenantsFixture(t, severalTenants())
			f.link("staff", "ann", made, staffAccount)
			f.lands(staffAccount, "staff", "ann", "claim:1")
			f.refused(left, "staff", "no claim rule names")
		})
	}
	t.Run("by tenant_claim, and the gate then takes rules", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		several := f.g.Identity
		f.g.Identity = &config.AuthIdentityMap{TenantClaim: "hd", AllowedTenants: map[string]string{"corp.example": "staff"}, SubjectClaim: "sub", Provision: config.ProvisionKnown}
		f.link("staff", "ann", "", staffAccount)
		if _, err := f.signIn(staffAccount); err != nil {
			t.Fatal(err)
		}
		f.g.Identity = several
		f.refused(left, "staff", "no claim rule names")
	})
	t.Run("not recorded, and never signed in since", func(t *testing.T) {
		f := newTenantsFixture(t, severalTenants())
		f.link("staff", "ann", "", staffAccount)
		f.refused(left, "staff", "does not say how")
		// The way back in for somebody who belongs there without the claim.
		f.unlink("staff", "ann")
		if err := f.st.UserIdentityLink(ctx, store.UserIdentityRow{TenantID: "staff", Subject: "ann", Gate: "google", Issuer: left.Issuer,
			ExternalSubject: left.Subject, LandedBy: store.IdentityLandedByOperator}, true); err != nil {
			t.Fatal(err)
		}
		f.lands(left, "staff", "ann", "link")
	})
	for made, holds := range map[string]bool{store.IdentityLandedByPerson: false, store.IdentityLandedByInvitation: true, store.IdentityLandedByOperator: true} {
		t.Run("a personal account linked by "+made+" before the rule was there", func(t *testing.T) {
			f := newTenantsFixture(t, severalTenants())
			f.link("staff", "ann", made, left)
			if holds {
				f.lands(left, "staff", "ann", "link")
			} else {
				f.refused(left, "staff", "linked the account without it")
			}
			// In a tenant no rule names, the person's own link holds.
			f.link("cust-a", "bob", made, otherAccount)
			f.lands(otherAccount, "cust-a", "bob", "link")
		})
	}
	for name, by := range map[string]string{"by an operator": store.IdentityLandedByOperator, "by the person": store.IdentityLandedByPerson} {
		t.Run("unlinked and linked again "+name, func(t *testing.T) {
			f := newTenantsFixture(t, severalTenants())
			f.lands(staffAccount, "staff", "google:s-1", "claim:1")
			operator := by == store.IdentityLandedByOperator
			if _, ok, err := f.st.UserIdentityUnlink(ctx, "staff", "google:s-1", "google", operator, time.Now().UTC()); err != nil || !ok {
				t.Fatalf("unlink = %v, %v", ok, err)
			}
			if err := f.st.UserIdentityLink(ctx, store.UserIdentityRow{TenantID: "staff", Subject: "google:s-1", Gate: "google", Issuer: left.Issuer,
				ExternalSubject: left.Subject, LandedBy: by}, operator); err != nil {
				t.Fatal(err)
			}
			f.refused(left, "staff", "no claim rule names")
			f.lands(staffAccount, "staff", "google:s-1", "claim:1")
		})
	}
}

// A website's invitation does not skip the approval of the tenant it invites
// into; an operator's is the approval.
func TestSeveralTenants_AWebsitesInvitationWaitsWhereNewUsersDo(t *testing.T) {
	pending, active := config.AuthNewUser{Status: store.UserStatusPending}, config.AuthNewUser{Status: "active"}
	rule := func(tenant string, nu config.AuthNewUser) []config.AuthTenantRule {
		return []config.AuthTenantRule{{Claim: "hd", Equals: "corp.example", Tenant: tenant, Provision: config.ProvisionAuto, NewUser: nu}}
	}
	for name, c := range map[string]struct {
		m    config.AuthIdentityMap
		want string
	}{
		"a rule of the tenant":     {config.AuthIdentityMap{NewUser: active, Rules: rule("acme", pending)}, store.UserStatusPending},
		"another tenant's rule":    {config.AuthIdentityMap{NewUser: active, Rules: rule("staff", pending)}, "active"},
		"the last rule's tenant":   {config.AuthIdentityMap{NewUser: active, OtherwiseTenant: "acme"}, store.UserStatusPending},
		"the last rule, elsewhere": {config.AuthIdentityMap{NewUser: active, OtherwiseTenant: "staff"}, "active"},
		"the deployment's floor":   {config.AuthIdentityMap{NewUser: pending, Rules: rule("acme", active)}, store.UserStatusPending},
	} {
		t.Run(name, func(t *testing.T) {
			f := inviteFixture(t)
			c.m.Tenants, c.m.Invitations, c.m.SubjectClaim = []string{"acme", "staff"}, true, "sub"
			gates := f.srv.cfg().ResolvedAuth.Gates
			for i := range gates {
				if gates[i].Name == "google" {
					gates[i].Identity = &c.m
				}
			}
			for bearer, want := range map[string]string{bSite: c.want, bAcmeOp: "active"} {
				out := f.invite(t, bearer, "?tenant=acme", `{"gate":"google","email":"new`+bearer+`@b.example","create":{}}`, 201)
				if u, err := f.st.UserGet(context.Background(), "acme", out["subject"].(string)); err != nil || u.Status != want {
					t.Errorf("%s made %+v, %v; want %s", bearer, u, err, want)
				}
			}
		})
	}
}

// The first sign-in at a rule, at the last rule and with an invitation, each
// several times at once: one user, and every sign-in is that user's.
func TestSeveralTenants_OneAccountManyTimesAtOnce(t *testing.T) {
	m := severalTenants()
	m.OtherwiseTenant = "lobby"
	for name, c := range map[string]struct {
		a               authgate.Assertion
		tenant, subject string
	}{
		"claim":      {staffAccount, "staff", "google:s-1"},
		"otherwise":  {googleAccount("o-9", "zoe@gmail.com", ""), "lobby", "google:o-9"},
		"invitation": {otherAccount, "cust-b", "bob"},
	} {
		f := newTenantsFixture(t, m)
		f.invite("cust-b", "bob", "bob@gmail.com")
		var wg sync.WaitGroup
		outs, errs := make([]identityLogin, 6), make([]error, 6)
		for i := range outs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				a := c.a
				a.Claims = map[string]any{}
				for k, v := range c.a.Claims {
					a.Claims[k] = v
				}
				outs[i], errs[i] = f.signIn(a)
			}()
		}
		wg.Wait()
		for i := range outs {
			if errs[i] != nil || outs[i].TenantID != c.tenant || outs[i].Subject != c.subject {
				t.Errorf("%s, sign-in %d = %+v, %v; want %s in %s", name, i, outs[i], errs[i], c.subject, c.tenant)
			}
		}
	}
}

func TestSeveralTenants_LinkFromTheAccountPage(t *testing.T) {
	rule := func(tenant string) []config.AuthTenantRule {
		return []config.AuthTenantRule{{Claim: "dept", Equals: "sales", Tenant: tenant, Provision: config.ProvisionKnown}}
	}
	acme := config.AuthIdentityMap{Tenants: []string{"acme", "other"}}
	own, others := acme, acme
	own.Rules, others.Rules = rule("acme"), rule("other")
	for name, c := range map[string]struct {
		m        config.AuthIdentityMap
		dept     string
		landedBy string // "" is refused
	}{
		"a listed tenant":     {acme, "", store.IdentityLandedByPerson},
		"a tenant not listed": {config.AuthIdentityMap{Tenants: []string{"other"}}, "", ""},
		// Linking one's own account does not loosen the rule that owns it.
		"an account of the user's rule": {own, "sales", store.IdentityLandedByClaim},
		"an account of another's rule":  {others, "sales", ""},
		// It would keep the person in after the organisation let them go.
		"an account the user's rule does not match": {own, "it", ""},
		"an account no rule says a word of":         {others, "it", store.IdentityLandedByPerson},
	} {
		t.Run(name, func(t *testing.T) {
			f, cookie, subject := linkFixture(t, c.m)
			if c.dept != "" {
				f.p.Set(func(p *oidctest.Provider) { p.Claims["dept"] = c.dept })
			}
			rec, redirect := f.startLink(t, linkReq(cookie, subject, `{"gate":"idp"}`))
			done := f.complete(t, f.authorize(t, redirect), cookieNamed(rec, loginCookiePlain))
			if got := !strings.Contains(done.Header().Get("Location"), "link_error"); got != (c.landedBy != "") {
				t.Fatalf("callback = %q, want landed by %q", done.Header().Get("Location"), c.landedBy)
			}
			if c.landedBy == "" {
				return
			}
			if row, err := f.st.UserIdentityGet(context.Background(), "idp", f.p.Issuer, "u-1"); err != nil || row.LandedBy != c.landedBy {
				t.Errorf("identity = %+v, %v; want landed by %q", row, err, c.landedBy)
			}
		})
	}
}

// An organisation's address is invited into its own tenant only, and a tenant
// the gate does not list invites nobody.
func TestSeveralTenants_WhoMayBeInvitedWhere(t *testing.T) {
	f := newGateFixture(t)
	m := config.AuthIdentityMap{Tenants: []string{"acme", "staff"}, Invitations: true, SubjectClaim: "sub",
		Rules: []config.AuthTenantRule{{Claim: "hd", Equals: "corp.example", Tenant: "staff", Provision: config.ProvisionAuto}}}
	g := identityGateCfg("google", m)
	g.OIDC = &config.AuthOIDCGate{Preset: config.OIDCPresetGoogle, Issuer: config.GoogleIssuer, AnyAccount: true}
	f.srv.cfg().ResolvedAuth.Gates = append(f.srv.cfg().ResolvedAuth.Gates, g)
	f.invite(t, bAcmeOp, "", `{"gate":"google","email":"bob@gmail.com","create":{}}`, 201)
	if out := f.invite(t, bAcmeOp, "", `{"gate":"google","email":"Ann@Corp.example","create":{}}`, 400); out["code"] != "email_domain_not_allowed" {
		t.Errorf("another organisation's address = %v", out)
	}
	f.invite(t, bAdmin, "?tenant=staff", `{"gate":"google","email":"ann@corp.example","create":{}}`, 201)
	if out := f.invite(t, bOtherOp, "", `{"gate":"google","email":"eve@gmail.com","create":{}}`, 400); out["code"] != "gate_takes_no_invitations" {
		t.Errorf("a tenant the gate does not list = %v", out)
	}
	code, out := f.call(t, bAdmin, "GET", "/v1/_authgate", "")
	if code != 200 {
		t.Fatalf("gates = %d %v", code, out)
	}
	for _, e := range out["gates"].([]any) {
		if e := e.(map[string]any); e["name"] == "google" && (len(e["tenants"].([]any)) != 2 || len(e["rules"].([]any)) != 1 || e["otherwise"] != "refuse") {
			t.Errorf("gate = %v", e)
		}
	}
}

// Through the browser's own route: the session is in the rule's tenant, and
// its record says which step chose it.
func TestSeveralTenants_FromTheCallbackToTheSession(t *testing.T) {
	m := config.AuthIdentityMap{Tenants: []string{"staff", "cust-a"}, Rules: []config.AuthTenantRule{
		{Claim: "dept", Equals: "sales", Tenant: "staff", Provision: config.ProvisionAuto,
			NewUser: config.AuthNewUser{AccessMode: "isolated", Groups: []string{}, Status: "active"}}}}
	f := newOIDCFixture(t, m, nil)
	sink := &captureSink{}
	f.s.SetTokenAudit(sink)
	f.p.Set(func(p *oidctest.Provider) { p.Claims["dept"] = "sales" })
	rec, _, _ := f.login(t, "")
	if rec.Code != http.StatusSeeOther || cookieNamed(rec, sessionCookiePlain) == nil {
		t.Fatalf("callback = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	var login *audit.Event
	for i := range sink.evs {
		if sink.evs[i].Action == "auth_login" {
			login = &sink.evs[i]
		}
	}
	if login == nil || login.ActorTenant != "staff" || login.AuthLandedBy != "claim:1" {
		t.Fatalf("auth_login = %+v", login)
	}
}
