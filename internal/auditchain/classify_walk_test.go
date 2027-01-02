package auditchain

import "testing"

// A read of a colleague's conversation is refused when it cannot be recorded,
// so its record is written before the answer and never queued.
func TestClassify_AnOpenedWalkIsSync(t *testing.T) {
	if got := classify("walk_opened"); got != classSync {
		t.Errorf("classify(walk_opened) = %v, want classSync", got)
	}
}
