package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	lchttp "github.com/denn-gubsky/loomcycle/internal/api/http"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// WHY: a run that names no caller may write a tenant credential only where no
// sign-in is configured, and the tool learns that from boot. Without the
// wiring it assumes sign-in, and a personal open-mode install would lose the
// writes with every other test still passing.
func TestWireAuth_TellsCredentialDefWhetherSignInIsConfigured(t *testing.T) {
	for name, token := range map[string]string{"open mode": "", "a token": "legacy-test-bearer"} {
		t.Run(name, func(t *testing.T) {
			st, err := teststore.Open(t, filepath.Join(t.TempDir(), "boot.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			cfg := &config.Config{Conversion: config.ConversionConfig{Mode: config.ConversionInProcess}}
			cfg.Env.AuthToken = token
			b := &boot{cfg: cfg, pr: &providerResolver{}, secrets: &secretSink{}, storeIface: st}
			b.buildTools()
			b.srv = lchttp.New(cfg, b.pr, b.allTools, concurrency.New(1, 1, time.Second), st)
			b.wireAuth()

			for tool, configured := range map[string]func(context.Context) bool{
				"CredentialDef": b.credentialDefTool.AuthConfigured, "AgentDef": b.agentDefTool.AuthConfigured,
			} {
				if configured == nil {
					t.Fatalf("%s is not told whether sign-in is configured", tool)
				}
				if got := configured(context.Background()); got != (token != "") {
					t.Errorf("%s: sign-in configured = %v, want %v", tool, got, token != "")
				}
			}
			// Without it a member's run is refused its own agent's credentials.
			if b.agentDefTool == nil || b.credentialDefTool.AgentDefs != b.agentDefTool {
				t.Error("CredentialDef cannot read who holds an agent")
			}
		})
	}
}
