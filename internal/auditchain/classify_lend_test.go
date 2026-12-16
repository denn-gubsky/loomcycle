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
