package http

import (
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// Under enforce a run follows its caller's rules as they change unless the
// operator turned that off: LOOMCYCLE_ACL_LIVE defaults on there, so a
// binding revoked mid-run reaches even a long interactive run (review
// 2026-11-29 B11, ruling R11). Compat and shadow keep the frozen set unless
// the flag is set; an explicit LOOMCYCLE_ACL_LIVE=0 keeps it frozen under
// enforce too. A tenant raised to enforce by acl_modes counts as enforce.
func TestLiveACL_OnByDefaultUnderEnforce(t *testing.T) {
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "tnt", ID: "u"}, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name     string
		mode     authz.Mode
		tenant   map[string]authz.Mode
		live     bool
		explicit bool
		want     bool
	}{
		{"enforce, unset", authz.ModeEnforce, nil, false, false, true},
		{"enforce, explicitly off", authz.ModeEnforce, nil, false, true, false},
		{"compat, unset", authz.ModeCompat, nil, false, false, false},
		{"shadow, unset", authz.ModeShadow, nil, false, false, false},
		{"compat, on", authz.ModeCompat, nil, true, true, true},
		{"compat, tenant raised to enforce", authz.ModeCompat, map[string]authz.Mode{"tnt": authz.ModeEnforce}, false, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := tokenAuthServer(t, "legacy")
			s.SetACLResolver(aclres.New(s.store, c.mode, 0))
			cfg := s.cfg()
			cfg.Env.ACLLive, cfg.Env.ACLLiveSet = c.live, c.explicit
			cfg.ResolvedACLModes = c.tenant
			if got := s.liveACLFor(eff) != nil; got != c.want {
				t.Errorf("live = %v, want %v", got, c.want)
			}
		})
	}
}
