package http

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authgate"
	"github.com/denn-gubsky/loomcycle/internal/authgate/oidc/oidctest"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC JK, phase 2: a gate that takes over the links of older ones.

func oldGate(name string, m config.AuthIdentityMap, domains ...string) config.AuthGate {
	m.SubjectClaim = "sub"
	return config.AuthGate{Name: name, Kind: "oidc", Label: name, Hidden: true, Identity: &m,
		OIDC: &config.AuthOIDCGate{Preset: config.OIDCPresetGoogle, Issuer: config.GoogleIssuer, AllowedDomains: domains, AnyAccount: len(domains) == 0}}
}

// newAdoptFixture has two older gates: old-staff admits corp.example into
// staff, old-any any account into cust-a.
func newAdoptFixture(t *testing.T, change func(m *config.AuthIdentityMap)) *tenantsFixture {
	m := severalTenants()
	m.AdoptLinks = []string{"old-staff", "old-any"}
	if change != nil {
		change(&m)
	}
	f := newTenantsFixture(t, m)
	known := config.ProvisionKnown
	f.s.cfg().ResolvedAuth.Gates = append(f.s.cfg().ResolvedAuth.Gates, f.g,
		oldGate("old-staff", config.AuthIdentityMap{Tenant: "staff", Provision: known}, "corp.example"),
		oldGate("old-any", config.AuthIdentityMap{Tenant: "cust-a", Provision: known}))
	return f
}

func (f *tenantsFixture) linkAt(gate, tenant, subject, landedBy string, a authgate.Assertion) {
	f.t.Helper()
	if _, err := f.st.UserGet(context.Background(), tenant, subject); isNotFound(err) {
		f.user(tenant, subject)
	}
	if err := f.st.UserIdentityCreate(context.Background(), store.UserIdentityRow{TenantID: tenant, Subject: subject, Gate: gate,
		Issuer: a.Issuer, ExternalSubject: a.Subject, LandedBy: landedBy}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *tenantsFixture) unlinkAt(gate, tenant, subject string, byOperator bool) {
	f.t.Helper()
	if _, ok, err := f.st.UserIdentityUnlink(context.Background(), tenant, subject, gate, byOperator, time.Now().UTC()); err != nil || !ok {
		f.t.Fatalf("unlink = %v, %v", ok, err)
	}
}

func TestAdoptLinks_TheSameUserComesIn(t *testing.T) {
	t.Run("an account no rule names", func(t *testing.T) {
		f := newAdoptFixture(t, nil)
		f.linkAt("old-any", "cust-a", "bob", "", otherAccount)
		f.lands(otherAccount, "cust-a", "bob", "link")
		f.sink.mu.Lock()
		ev := f.sink.evs[len(f.sink.evs)-1]
		f.sink.mu.Unlock()
		if ev.Action != "auth_identity_linked" || ev.TargetSubject != "bob" || !strings.Contains(ev.AuthReason, "old-any") {
			t.Errorf("record = %+v", ev)
		}
		// Linked here now: the older gate is not asked again.
		f.g.Identity.AdoptLinks = nil
		f.lands(otherAccount, "cust-a", "bob", "link")
	})
	t.Run("a staff account in its rule's tenant", func(t *testing.T) {
		f := newAdoptFixture(t, nil)
		f.linkAt("old-staff", "staff", "ann", "", staffAccount)
		if out := f.lands(staffAccount, "staff", "ann", "claim:1"); out.Created {
			t.Error("made a new user beside the linked one")
		}
		if got := f.landedBy(staffAccount); got != store.IdentityLandedByClaim {
			t.Errorf("landed_by = %q", got)
		}
		f.refused(googleAccount("s-1", "ann@gmail.com", ""), "staff", "no claim rule names")
	})
	t.Run("the first gate with a usable link", func(t *testing.T) {
		f := newAdoptFixture(t, func(m *config.AuthIdentityMap) { m.AdoptLinks = []string{"old-staff", "old-any", "old-b"} })
		f.s.cfg().ResolvedAuth.Gates = append(f.s.cfg().ResolvedAuth.Gates, oldGate("old-b", config.AuthIdentityMap{Tenant: "cust-b"}))
		f.linkAt("old-staff", "staff", "bob-s", store.IdentityLandedByInvitation, otherAccount)
		f.linkAt("old-any", "cust-a", "bob", "", otherAccount)
		f.linkAt("old-b", "cust-b", "bob-b", "", otherAccount)
		f.lands(otherAccount, "cust-a", "bob", "link")
	})
	t.Run("before an invitation and the last rule", func(t *testing.T) {
		f := newAdoptFixture(t, func(m *config.AuthIdentityMap) { m.OtherwiseTenant = "lobby" })
		f.linkAt("old-any", "cust-a", "bob", "", otherAccount)
		f.invite("cust-b", "bob-b", "bob@gmail.com")
		f.lands(otherAccount, "cust-a", "bob", "link")
	})
	t.Run("several times at once", func(t *testing.T) {
		f := newAdoptFixture(t, nil)
		f.linkAt("old-any", "cust-a", "bob", "", otherAccount)
		errs := make(chan error, 6)
		for range 6 {
			go func() {
				out, err := f.signIn(googleAccount("o-1", "bob@gmail.com", ""))
				if err == nil && out.Subject != "bob" {
					err = errors.New("signed in as " + out.Subject)
				}
				errs <- err
			}()
		}
		for range 6 {
			if err := <-errs; err != nil {
				t.Error(err)
			}
		}
	})
}

func TestAdoptLinks_ALinkThatDoesNotCount(t *testing.T) {
	left := googleAccount("s-1", "ann@gmail.com", "")
	t.Run("the claim rule names another tenant", func(t *testing.T) {
		f := newAdoptFixture(t, nil)
		f.linkAt("old-any", "cust-a", "ann", "", staffAccount)
		f.lands(staffAccount, "staff", "google:s-1", "claim:1")
	})
	t.Run("the older gate does not admit the account any more", func(t *testing.T) {
		f := newAdoptFixture(t, func(m *config.AuthIdentityMap) { m.Rules = nil })
		f.linkAt("old-staff", "staff", "ann", "", staffAccount)
		f.refused(left, "", "no rule, link or invitation")
	})
	t.Run("the older gate asks for a domain and no rule here does", func(t *testing.T) {
		// Copied now, the link would hold after the account left the domain.
		f := newAdoptFixture(t, func(m *config.AuthIdentityMap) { m.Rules = nil })
		f.linkAt("old-staff", "staff", "ann", "", staffAccount)
		f.refused(staffAccount, "", "no rule, link or invitation")
	})
	t.Run("the older gate maps a claim and no rule here does", func(t *testing.T) {
		f := newAdoptFixture(t, func(m *config.AuthIdentityMap) { m.Rules, m.AdoptLinks = nil, []string{"old-claim"} })
		f.s.cfg().ResolvedAuth.Gates = append(f.s.cfg().ResolvedAuth.Gates, oldGate("old-claim",
			config.AuthIdentityMap{TenantClaim: "hd", AllowedTenants: map[string]string{"corp.example": "staff"}}))
		f.linkAt("old-claim", "staff", "ann", "", staffAccount)
		f.refused(staffAccount, "", "no rule, link or invitation")
	})
	t.Run("the older gate has a rule for the account and this one does not", func(t *testing.T) {
		f := newAdoptFixture(t, func(m *config.AuthIdentityMap) { m.Rules, m.AdoptLinks = nil, []string{"old-rules"} })
		f.s.cfg().ResolvedAuth.Gates = append(f.s.cfg().ResolvedAuth.Gates, oldGate("old-rules", severalTenants()))
		f.linkAt("old-rules", "staff", "ann", "", staffAccount)
		f.refused(staffAccount, "", "no rule, link or invitation")
		f.linkAt("old-rules", "cust-a", "bob", store.IdentityLandedByInvitation, otherAccount)
		f.lands(otherAccount, "cust-a", "bob", "link")
	})
	t.Run("a rule matches a domain the older gate does not admit", func(t *testing.T) {
		f := newAdoptFixture(t, func(m *config.AuthIdentityMap) { m.Rules[0].Equals = "new.example" })
		f.linkAt("old-staff", "staff", "ann", "", staffAccount)
		f.lands(googleAccount("s-1", "ann@new.example", "new.example"), "staff", "google:s-1", "claim:1")
	})
	t.Run("a rule names its tenant and the link says nothing", func(t *testing.T) {
		f := newAdoptFixture(t, func(m *config.AuthIdentityMap) { m.Rules[0].Tenant = "cust-a" })
		f.linkAt("old-any", "cust-a", "bob", "", otherAccount)
		f.refused(otherAccount, "", "no rule, link or invitation")
	})
	t.Run("a rule names its tenant and the person linked it", func(t *testing.T) {
		f := newAdoptFixture(t, func(m *config.AuthIdentityMap) { m.Rules[0].Tenant = "cust-a" })
		f.linkAt("old-any", "cust-a", "bob", store.IdentityLandedByPerson, otherAccount)
		f.refused(otherAccount, "", "no rule, link or invitation")
	})
	t.Run("made by a claim", func(t *testing.T) {
		f := newAdoptFixture(t, func(m *config.AuthIdentityMap) { m.Rules = nil })
		f.linkAt("old-any", "cust-a", "bob", store.IdentityLandedByClaim, otherAccount)
		f.refused(otherAccount, "", "no rule, link or invitation")
	})
	t.Run("a tenant this gate does not list", func(t *testing.T) {
		f := newAdoptFixture(t, func(m *config.AuthIdentityMap) { m.Tenants = []string{"staff", "cust-b"} })
		f.linkAt("old-any", "cust-a", "bob", "", otherAccount)
		f.refused(otherAccount, "", "no rule, link or invitation")
	})
	t.Run("outside the older gate's own tenant", func(t *testing.T) {
		f := newAdoptFixture(t, nil)
		f.linkAt("old-any", "cust-b", "bob", "", otherAccount)
		f.refused(otherAccount, "", "no rule, link or invitation")
	})
	t.Run("a gate the config does not name", func(t *testing.T) {
		f := newAdoptFixture(t, func(m *config.AuthIdentityMap) { m.AdoptLinks = []string{"old-staff"} })
		f.linkAt("old-any", "cust-a", "bob", "", otherAccount)
		f.refused(otherAccount, "", "no rule, link or invitation")
	})
	t.Run("a disabled user", func(t *testing.T) {
		f := newAdoptFixture(t, nil)
		f.linkAt("old-any", "cust-a", "bob", "", otherAccount)
		disabled := "disabled"
		if err := f.st.UserUpdate(context.Background(), "cust-a", "bob", store.UserPatch{Status: &disabled}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.signIn(otherAccount); !errors.Is(err, errUserDisabled) {
			t.Errorf("sign-in = %v, want the user is disabled", err)
		}
	})
	t.Run("unlinked at this gate since", func(t *testing.T) {
		f := newAdoptFixture(t, nil)
		f.linkAt("old-any", "cust-a", "bob", "", otherAccount)
		f.lands(otherAccount, "cust-a", "bob", "link")
		f.unlink("cust-a", "bob")
		f.refused(otherAccount, "cust-a", "unlinked")
	})
}

// Whoever was removed at an older gate is removed at the one that replaces it.
func TestAdoptLinks_AnUnlinkAtAnOlderGateCounts(t *testing.T) {
	t.Run("for the claim rule", func(t *testing.T) {
		f := newAdoptFixture(t, nil)
		f.linkAt("old-staff", "staff", "ann", "", staffAccount)
		f.unlinkAt("old-staff", "staff", "ann", true)
		f.refused(staffAccount, "staff", "unlinked")
		f.noUser("staff", "google:s-1")
	})
	t.Run("in another tenant it does not bind the rule", func(t *testing.T) {
		f := newAdoptFixture(t, nil)
		f.linkAt("old-any", "cust-a", "ann", "", staffAccount)
		f.unlinkAt("old-any", "cust-a", "ann", true)
		f.lands(staffAccount, "staff", "google:s-1", "claim:1")
	})
	t.Run("for the last rule", func(t *testing.T) {
		f := newAdoptFixture(t, func(m *config.AuthIdentityMap) { m.OtherwiseTenant = "lobby" })
		f.linkAt("old-any", "cust-a", "bob", "", otherAccount)
		f.unlinkAt("old-any", "cust-a", "bob", true)
		f.refused(otherAccount, "cust-a", "unlinked")
		f.noUser("lobby", "google:o-1")
	})
	t.Run("for an invitation made before it", func(t *testing.T) {
		f := newAdoptFixture(t, nil)
		f.linkAt("old-any", "cust-a", "bob", "", otherAccount)
		f.invite("cust-a", "bob-2", "bob@gmail.com")
		time.Sleep(2 * time.Millisecond)
		f.unlinkAt("old-any", "cust-a", "bob", true)
		f.refused(otherAccount, "cust-a", "unlinked")
	})
	t.Run("not for an invitation made after it", func(t *testing.T) {
		f := newAdoptFixture(t, nil)
		f.linkAt("old-any", "cust-a", "bob", "", otherAccount)
		f.unlinkAt("old-any", "cust-a", "bob", true)
		time.Sleep(2 * time.Millisecond)
		f.invite("cust-a", "bob-2", "bob@gmail.com")
		f.lands(otherAccount, "cust-a", "bob-2", "invitation")
	})
	t.Run("until an operator links it again there", func(t *testing.T) {
		f := newAdoptFixture(t, nil)
		f.linkAt("old-any", "cust-a", "bob", "", otherAccount)
		f.unlinkAt("old-any", "cust-a", "bob", true)
		if err := f.st.UserIdentityLink(context.Background(), store.UserIdentityRow{TenantID: "cust-a", Subject: "bob", Gate: "old-any",
			Issuer: otherAccount.Issuer, ExternalSubject: otherAccount.Subject, LandedBy: store.IdentityLandedByOperator}, true); err != nil {
			t.Fatal(err)
		}
		f.lands(otherAccount, "cust-a", "bob", "link")
	})
}

// The account page: an account an operator took away at an older gate is not
// its person's to link here.
func TestAdoptLinks_TheAccountPageDoesNotBringBackAnOperatorsUnlink(t *testing.T) {
	for name, byOperator := range map[string]bool{"by an operator": true, "by the person": false} {
		t.Run(name, func(t *testing.T) {
			f, cookie, subject := linkFixture(t, config.AuthIdentityMap{Tenants: []string{"acme"}, AdoptLinks: []string{"older"}})
			ctx := context.Background()
			if err := f.st.UserIdentityCreate(ctx, store.UserIdentityRow{TenantID: "acme", Subject: subject, Gate: "older", Issuer: f.p.Issuer, ExternalSubject: "u-1"}); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := f.st.UserIdentityUnlink(ctx, "acme", subject, "older", byOperator, time.Now().UTC()); err != nil || !ok {
				t.Fatalf("unlink = %v, %v", ok, err)
			}
			f.p.Set(func(*oidctest.Provider) {})
			rec, redirect := f.startLink(t, linkReq(cookie, subject, `{"gate":"idp"}`))
			done := f.complete(t, f.authorize(t, redirect), cookieNamed(rec, loginCookiePlain))
			if got := strings.Contains(done.Header().Get("Location"), "link_error=account_unlinked"); got != byOperator {
				t.Errorf("callback = %q", done.Header().Get("Location"))
			}
		})
	}
}

func TestHiddenGate_IsOffTheSignInPageAndStillListed(t *testing.T) {
	f := newAdoptFixture(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/ui/login-config.json", nil)
	names := map[string]bool{}
	for _, g := range f.s.loginConfig(req).Gates {
		names[g.Name] = true
	}
	if !names["google"] || names["old-any"] || names["old-staff"] {
		t.Errorf("sign-in page gates = %v, want google and neither older gate", names)
	}
	if _, ok := f.s.identityGate("old-any"); !ok {
		t.Error("a hidden gate no longer signs anybody in")
	}
}
