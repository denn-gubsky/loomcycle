package builtin

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// A registration that cannot be read is not judged: neither a member nor an
// operator writes over it blind.
func TestJudgeRegistration_AnUnreadableRegistrationIsRefused(t *testing.T) {
	c, _ := agentCredFixture(t)
	for who, scope := range map[string]string{"member": auth.ScopeRunsCreate, "operator": auth.ScopeTenant} {
		ctx := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "tnt", Subject: "a", Scopes: []string{scope}})
		if live, err := JudgeRegistration(ctx, registeredFault{c.AgentDefs.Store}, "tnt", "desk"); err == nil || !strings.Contains(err.Error(), "store down") || live != nil {
			t.Errorf("%s: %v %v, want the store's fault", who, live, err)
		}
	}
}
