package main

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"

	"github.com/denn-gubsky/loomcycle/internal/fluidfeed"
)

// startFluidFeeds starts the runner of FluidUI surfaces' feeds (RFC HR
// §3.2) when surfaces are on. Every replica runs one; a surface's lease on
// its exposure row decides which runs its feeds, so no advisory lock is
// needed.
func (b *boot) startFluidFeeds() {
	ws := b.cfg.Workspace.Resolved()
	if b.storeIface == nil || b.workspaces == nil || !ws.Surface.Enabled {
		return
	}
	holder := b.cfg.Env.ReplicaID
	if holder == "" {
		// One process: any value no other process holds will do.
		var buf [8]byte
		_, _ = rand.Read(buf[:])
		holder = "proc-" + hex.EncodeToString(buf[:])
	}
	r := &fluidfeed.Runner{
		Store:        b.storeIface,
		Bus:          b.channelBus,
		Holder:       holder,
		MaxDataBytes: ws.Surface.MaxDataBytes,
		Logger:       slog.Default(),
	}
	if b.sysPublisher != nil {
		r.Note = fluidfeed.InputNoter(b.sysPublisher)
	}
	goSupervised(b.bgCtx, "fluidfeed.runner", r.Run)
	slog.Info("fluid feeds: runner started", "holder", holder)
}
