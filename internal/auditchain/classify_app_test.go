package auditchain

import "testing"

// RFC IO: a workspace program's write is one record per call, so it is
// queued with the other per-call observations rather than written before
// the program gets its answer.
func TestClassify_AProgramsCallIsObserved(t *testing.T) {
	if got := classify("app_call"); got != classObserved {
		t.Errorf("classify(app_call) = %v, want classObserved", got)
	}
}
