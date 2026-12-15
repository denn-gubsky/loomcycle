package http

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/useraddr"
)

// RFC IF Q6: an oidc_fallback_email client whose person has no trusted
// verified address gets the git.author fallback address, marked
// unverified, in the id_token and userinfo alike; without the setting the
// claim stays out.
func TestOIDC_FallbackEmailOnlyForAMarkedClientAndNeverVerified(t *testing.T) {
	f := newAppFixture(t, "tenant")
	untrusted := func(cc *config.AuthClientConfig) { cc.OIDCEmailGates = []string{"entra"} }
	f.withOIDC(t, untrusted)
	tok := f.rpSignIn(t, "openid email")
	claims, _ := verifyAgainst(t, f.jwks(t), tok["id_token"].(string))
	if claims["email"] != nil || claims["email_verified"] != nil {
		t.Fatalf("an unmarked client got an address: %v", claims)
	}

	f.setRP(t, untrusted, func(cc *config.AuthClientConfig) { cc.OIDCFallbackEmail = true })
	want := useraddr.Local("google:100") + "@acme.users.loomcycle.invalid"
	tok = f.rpSignIn(t, "openid email")
	claims, _ = verifyAgainst(t, f.jwks(t), tok["id_token"].(string))
	if claims["email"] != want || claims["email_verified"] != false {
		t.Fatalf("id_token email = %v verified %v, want %s unverified", claims["email"], claims["email_verified"], want)
	}
	rec, ui := f.get(t, f.s.handleOIDCUserinfo, "/v1/_oauth/userinfo", tok["access_token"].(string))
	if rec.Code != 200 || ui["email"] != want || ui["email_verified"] != false {
		t.Fatalf("userinfo = %d %v, want email %s unverified", rec.Code, ui, want)
	}

	// The address follows git.author even in mode operator: here the
	// switch off gives the form without the tenant.
	off := false
	f.s.cfg().Git.Author.TenantInAddress = &off
	tok = f.rpSignIn(t, "openid email")
	claims, _ = verifyAgainst(t, f.jwks(t), tok["id_token"].(string))
	if claims["email"] != "google-100@users.loomcycle.invalid" || claims["email_verified"] != false {
		t.Fatalf("tenant_in_address false: id_token email = %v verified %v", claims["email"], claims["email_verified"])
	}

	// A verified address from a trusted gate still wins, verified.
	f.setRP(t, func(cc *config.AuthClientConfig) { cc.OIDCFallbackEmail = true })
	tok = f.rpSignIn(t, "openid email")
	claims, _ = verifyAgainst(t, f.jwks(t), tok["id_token"].(string))
	if claims["email"] != "100@acme.example" || claims["email_verified"] != true {
		t.Fatalf("a trusted verified address: %v", claims)
	}
	// Without the email scope, nothing.
	tok = f.rpSignIn(t, "openid")
	claims, _ = verifyAgainst(t, f.jwks(t), tok["id_token"].(string))
	if claims["email"] != nil {
		t.Fatalf("an address without the email scope: %v", claims)
	}
}
