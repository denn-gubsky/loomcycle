package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lanegate"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// buildMediaTool builds the Media tool from the media: block (RFC IT), nil when
// there is none: like Decision, a tool whose every call would fail is offered to
// no agent. Its ledger is bound once the server exists.
func buildMediaTool(cfg *config.Config, reg providerGetter, sched *concurrency.CallScheduler, file *builtin.File) *builtin.Media {
	if !cfg.Media.Enabled() {
		return nil
	}
	timeout := time.Duration(cfg.Media.TimeoutSeconds) * time.Second
	images := map[string]providers.ImageGenerator{}
	engines := map[string]builtin.MediaEngine{}
	for _, name := range cfg.Media.ProfileNames() {
		ref := cfg.Models[cfg.Media.Profiles[name].Model]
		g := images[ref.Provider]
		if g == nil {
			// One wrapper per provider: the built-in floor is its own.
			g = lanegate.WrapImageGenerator(ref.Provider, liveImages{reg: reg, id: ref.Provider}, sched, timeout)
			images[ref.Provider] = g
		}
		engines[name] = builtin.MediaEngine{Provider: ref.Provider, Model: ref.Model, License: ref.License, Images: g}
		if _, err := reg.Get(ref.Provider); err != nil {
			slog.Warn("media: a profile's provider is not available, so its calls will fail", "profile", name, "provider", ref.Provider, "err", err)
			continue
		}
		slog.Info("media: profile", "name", name, "makes", cfg.Media.Profiles[name].Makes, "provider", ref.Provider, "model", ref.Model)
	}
	return &builtin.Media{Config: cfg.Media, Engines: engines, File: file}
}

type providerGetter interface {
	Get(id string) (providers.Provider, error)
}

// liveImages finds the provider at each call, so one rebuilt by a config
// reload (a new base_url or key) serves the next picture.
type liveImages struct {
	reg providerGetter
	id  string
}

func (l liveImages) GenerateImage(ctx context.Context, req providers.ImageRequest) (providers.ImageResponse, error) {
	p, err := l.reg.Get(l.id)
	if err != nil {
		return providers.ImageResponse{}, err
	}
	g, ok := providers.As[providers.ImageGenerator](p)
	if !ok {
		return providers.ImageResponse{}, fmt.Errorf("provider %q makes no pictures", l.id)
	}
	return g.GenerateImage(ctx, req)
}
