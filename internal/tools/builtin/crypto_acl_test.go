package builtin

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// The Crypto tool asks the caller's rules `use crypto:<scope>` of every stored
// key it resolves and `use credential:<scope>:<name>` of an ordinary
// credential named as key material (review 2026-11-29 B-3, ruling R10): a
// rule naming one scope or one credential holds, where before only the
// type-level route question was asked and such a rule decided nothing.
func TestCrypto_AUseDenyOnTheKeysScopeOrCredentialRefusesTheOp(t *testing.T) {
	c, cd, base := cryptoFixture(t, "tenant", "agent")
	for _, body := range []string{
		`{"op":"generate","scope":"tenant","name":"tk","key_type":"aes-256-gcm"}`,
		`{"op":"generate","scope":"agent","name":"ak","key_type":"aes-256-gcm"}`,
		`{"op":"create","scope":"tenant","name":"partner","value":"0123456789abcdef0123456789abcdef-shared"}`,
		`{"op":"create","scope":"tenant","name":"other","value":"0123456789abcdef0123456789abcdef-other"}`,
	} {
		_, res := credExec(t, cd, base, body)
		mustOK(t, body, res)
	}
	ctx := tools.UpdateRunPolicy(base, func(rp *tools.RunPolicy) {
		rp.ACL = aclSet(t,
			authz.Rule{Effect: authz.Deny, Actions: []string{"use"}, Resources: []string{"crypto:tenant"}},
			authz.Rule{Effect: authz.Deny, Actions: []string{"use"}, Resources: []string{"credential:tenant:partner"}})
	})
	_, res := cryptoExec(t, c, ctx, `{"op":"encrypt","key":"tk","plaintext":"x"}`)
	refusedByACL(t, "encrypt with a tenant key", res)
	_, res = cryptoExec(t, c, ctx, `{"op":"mac","cred":"partner","key_type":"hmac-sha256","key_encoding":"raw","data":"body"}`)
	refusedByACL(t, "mac with a denied credential", res)
	_, res = cryptoExec(t, c, ctx, `{"op":"encrypt","key":"ak","plaintext":"x"}`)
	allowed(t, "encrypt with an agent key", res)
	// Without a set, nothing is asked.
	_, res = cryptoExec(t, c, base, `{"op":"encrypt","key":"tk","plaintext":"x"}`)
	allowed(t, "encrypt with no set", res)
}
