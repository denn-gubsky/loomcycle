package acltest

import (
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// A member may name a tenant credential and read its metadata, and may not
// create, replace, rotate, retire or delete one, in any access-control mode
// and on any transport. Its own user-scope credentials stay its own, and the
// operator is not narrowed.
func TestTenantCredential_AMemberCannotChangeOneInAnyModeOnAnyTransport(t *testing.T) {
	cred := func(body string) call {
		return call{"credentialdef", body, http.MethodPost, "/v1/_credentialdef", body, credentialRPC}
	}
	for _, mode := range []authz.Mode{authz.ModeCompat, authz.ModeShadow, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			e := newInstanceEnv(t, mode)
			for _, seed := range []string{
				`{"op":"create","scope":"tenant","name":"S","value":"operator-value","username":"ops-user"}`,
				`{"op":"generate","scope":"tenant","name":"K","key_type":"hmac-sha256"}`,
			} {
				if o := e.viaHTTP(operator, cred(seed)); !o.allowed {
					t.Fatalf("operator seed: %s", o.raw)
				}
			}
			for name, via := range map[string]func(string, call) outcome{"http": e.viaHTTP, "grpc": e.viaGRPC, "mcp": e.viaMCP} {
				for _, body := range []string{
					`{"op":"create","scope":"tenant","name":"S","value":"member-value"}`,
					`{"op":"create","name":"S","value":"member-value"}`, // tenant is the default scope
					`{"op":"create","scope":"tenant","name":"ANTHROPIC_API_KEY","value":"member-value"}`,
					`{"op":"create","scope":"tenant","usage":"crypto","name":"K2","key_type":"hmac-sha256","value":"AAAA"}`,
					`{"op":"create","scope":"tenant","usage":"oauth","name":"O","oauth":{"resource":"https://mcp.example.com"}}`,
					`{"op":"delete","scope":"tenant","name":"S"}`,
					`{"op":"set_lend_to","scope":"tenant","name":"S","lend_to":[]}`,
					`{"op":"generate","scope":"tenant","name":"K3","key_type":"hmac-sha256"}`,
					`{"op":"rotate","scope":"tenant","name":"K"}`,
					`{"op":"set_min_version","scope":"tenant","name":"K","min_version":1}`,
					`{"op":"delete_version","scope":"tenant","name":"K","version":1}`,
					`{"op":"export_key","scope":"tenant","name":"K","passphrase":"a-long-enough-passphrase"}`,
					`{"op":"import_key","scope":"tenant","name":"K4","blob":"x","passphrase":"a-long-enough-passphrase"}`,
					`{"op":"oauth_connect_start","scope":"tenant","name":"O"}`,
					`{"op":"oauth_disconnect","scope":"tenant","name":"O"}`,
				} {
					o := via(member, cred(body))
					if o.allowed || !(strings.Contains(o.raw, "managed by a tenant operator") || strings.Contains(o.raw, aclRefusal)) {
						t.Errorf("%s: member %s = allowed %v, %s; want refused", name, body, o.allowed, o.raw)
					}
				}
				// use stays: the metadata, never the value.
				for _, body := range []string{`{"op":"get","scope":"tenant","name":"S"}`, `{"op":"list","scope":"tenant"}`} {
					o := via(member, cred(body))
					if !o.allowed || !strings.Contains(o.raw, "ops-user") {
						t.Errorf("%s: member %s = %s, want the operator's credential, unchanged", name, body, o.raw)
					}
					if strings.Contains(o.raw, "operator-value") {
						t.Errorf("%s: member %s returned the value", name, body)
					}
				}
				if o := via(member, cred(`{"op":"list","scope":"tenant"}`)); strings.Contains(o.raw, "ANTHROPIC_API_KEY") {
					t.Errorf("%s: a member created a tenant credential: %s", name, o.raw)
				}
				for _, body := range []string{
					`{"op":"create","scope":"user","name":"mine","value":"v1"}`,
					`{"op":"create","scope":"user","name":"mine","value":"v2"}`,
					`{"op":"delete","scope":"user","name":"mine"}`,
				} {
					if o := via(member, cred(body)); !o.allowed {
						t.Errorf("%s: member's own %s refused: %s", name, body, o.raw)
					}
				}
				for _, body := range []string{
					`{"op":"create","scope":"tenant","name":"T","value":"v1"}`,
					`{"op":"create","scope":"tenant","name":"T","value":"v2"}`,
					`{"op":"rotate","scope":"tenant","name":"K"}`,
					`{"op":"delete","scope":"tenant","name":"T"}`,
				} {
					if o := via(operator, cred(body)); !o.allowed {
						t.Errorf("%s: operator %s refused: %s", name, body, o.raw)
					}
				}
			}
		})
	}
}

// An operator may let a member manage one tenant credential with a rule, and
// the rule gives that name and no other in the default mode too.
func TestTenantCredential_ARuleLetsAMemberManageTheNameItNames(t *testing.T) {
	e := newInstanceEnv(t, authz.ModeCompat)
	e.bindMemberDeny("shared-token", `[{"effect":"allow","actions":["manage"],"resources":["credential:tenant:shared"]}]`)
	for name, want := range map[string]bool{"shared": true, "other": false} {
		body := `{"op":"create","scope":"tenant","name":"` + name + `","value":"v"}`
		o := e.viaHTTP(member, call{method: http.MethodPost, path: "/v1/_credentialdef", body: body})
		if o.allowed != want {
			t.Errorf("member creates %q: allowed=%v (%s), want %v", name, o.allowed, o.raw, want)
		}
	}
}
