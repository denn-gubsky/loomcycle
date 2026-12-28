package codejs

import (
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// init registers the code-js driver with the RFC BF driver registry.
// Registration records only the factory — it neither reads the
// LOOMCYCLE_CODE_AGENTS_* env nor builds the provider (cmd/loomcycle does, for
// a config that declares it). The canonical
// dialect is "code-js" (the synthetic goja-replay "wire").
func init() {
	providers.RegisterDriver("code-js", []string{"code-js"}, newFromOptions)
}

// newFromOptions builds a code-js Provider from the registry DriverOptions — the
// config-driven construction the resolver uses (the RFC BF replacement for the
// pre-registry hardcoded codejs.New(codejs.Config{})). code-js has no HTTP shape
// — its Config comes from the options map (code_root / deterministic /
// run_timeout_seconds / max_wall_seconds), which cmd/loomcycle's toDriverOptions populates from the
// LOOMCYCLE_CODE_AGENTS_* env (an explicit `providers:` entry overrides that).
func newFromOptions(o providers.DriverOptions) (providers.Provider, error) {
	cfg := Config{Logger: o.Logger}
	if o.CodeSlots != nil {
		cfg.Bodies = o.CodeSlots.Agents
	}
	if root, ok := providers.StringOption(o.Options, "code_root"); ok {
		cfg.CodeRoot = root
	}
	if det, ok := providers.BoolOption(o.Options, "deterministic"); ok {
		cfg.Deterministic = det
	}
	if secs, ok := providers.IntOption(o.Options, "run_timeout_seconds"); ok {
		cfg.RunTimeout = time.Duration(secs) * time.Second
	}
	if secs, ok := providers.IntOption(o.Options, "max_wall_seconds"); ok {
		cfg.MaxWall = time.Duration(secs) * time.Second
	}
	p := New(cfg)
	if o.ID != "" {
		p.id = o.ID
	}
	p.capsPatch = o.Capabilities
	providers.WarnUnknownOptions(o.Logger, "code-js", o.Options, "code_root", "deterministic", "run_timeout_seconds", "max_wall_seconds")
	return p, nil
}
