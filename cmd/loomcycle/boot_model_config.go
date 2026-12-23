package main

import (
	"context"
	"log/slog"
)

// startModelConfig loads the stored model configuration (RFC IU) and keeps it
// current. A store that cannot be read at boot does not stop it: the next run
// reads again, and is refused rather than sent to the operator's models while
// it is not known what its tenant chose.
func (b *boot) startModelConfig() {
	m := b.srv.ModelConfigManager()
	if m == nil {
		return
	}
	if err := m.Refresh(context.Background()); err != nil {
		slog.Warn("could not load the stored model configuration at boot", "err", err)
	}
	goSupervised(b.bgCtx, "modelconfig.refresh", m.Run)
}
