package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// WHY: a credential a member wrote as an agent's holder is used only while
// they hold it, and the engine learns who holds an agent from boot. Without
// the wiring it refuses every such credential, with every other test still
// passing.
func TestWireCredentials_TellsTheEngineWhoHoldsAnAgent(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "boot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{Conversion: config.ConversionConfig{Mode: config.ConversionInProcess}}
	cfg.Env.SecretKey = base64.StdEncoding.EncodeToString(make([]byte, 32))
	b := &boot{cfg: cfg, pr: &providerResolver{}, secrets: &secretSink{}, storeIface: st}
	b.buildTools()
	b.agentDefTool.Store = st // as wireMemory, which boot runs first
	b.wireCredentials()

	if _, err := st.AgentDefCreate(ctx, store.AgentDefRow{DefID: "def_helper", Name: "helper", TenantID: "acme",
		Definition: json.RawMessage(`{"system_prompt":"x"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := st.AgentDefSetActive(ctx, "acme", "helper", "def_helper", "", store.DefPromoter{Class: store.DefPromoterMember,
		Subject: &authz.SubjectRef{TenantID: "acme", Subject: "alice", Class: "member"}}); err != nil {
		t.Fatal(err)
	}
	for writer, held := range map[string]bool{"alice": true, "bob": false} {
		id := credential.Identity{TenantID: "acme", Scope: "agent", ScopeID: "helper", Name: "K_" + writer}
		if _, err := b.credEngine.PutInlineUnplaced(ctx, id, "v", nil, nil, nil, nil, &credential.Writer{TenantID: "acme", Subject: writer}); err != nil {
			t.Fatal(err)
		}
		res, _, err := b.credEngine.Resolve(ctx, "acme", "helper", "", id.Name)
		if held && (err != nil || res.Value != "v") {
			t.Errorf("the holder's credential = %q (%v), want it used", res.Value, err)
		}
		if !held && !errors.Is(err, credential.ErrFormerHolder) {
			t.Errorf("another member's credential = %q (%v), want it refused", res.Value, err)
		}
	}
}
