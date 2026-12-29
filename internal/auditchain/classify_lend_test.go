package auditchain

import "testing"

// RFC IK: a use of a lent credential is one record per MCP request or model
// call, so it is queued with the other per-call observations; a change of a
// credential's lend_to is a state change and is written before Record
// returns.
func TestClassify_ALentCredentialUseIsObservedAndALendChangeIsSync(t *testing.T) {
	if got := classify("credential_lent_use"); got != classObserved {
		t.Errorf("classify(credential_lent_use) = %v, want classObserved", got)
	}
	if got := classify("credential_lend_set"); got != classSync {
		t.Errorf("classify(credential_lend_set) = %v, want classSync", got)
	}
}

// Every change of a stored credential is a state change: written before
// Record returns, never queued where a flood could drop it.
func TestClassify_ACredentialChangeIsSync(t *testing.T) {
	for _, action := range []string{"credential_set", "credential_deleted", "credential_placed", "credential_place_deleted",
		"crypto_key_create", "crypto_key_delete", "oauth_create", "oauth_delete"} {
		if got := classify(action); got != classSync {
			t.Errorf("classify(%s) = %v, want classSync", action, got)
		}
	}
}
