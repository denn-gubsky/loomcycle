package builtin

import (
	"fmt"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A write that lost to other writers stored nothing, so every op says it may
// be sent again.
func TestCredentialDef_AWriteLostToOthersIsRetryable(t *testing.T) {
	err := fmt.Errorf("store: %w", credential.ErrRowChanged)
	for name, res := range map[string]tools.Result{
		"key op": keyOpFailure("rotate", "k", "tenant", err),
		"write":  credentialWriteFailure("create", err),
	} {
		if !res.IsError || res.Error == nil || res.Error.Category != tools.CategoryTransient || !res.Error.Retryable {
			t.Errorf("%s: %+v (%+v), want a retryable transient error", name, res, res.Error)
		}
	}
}
