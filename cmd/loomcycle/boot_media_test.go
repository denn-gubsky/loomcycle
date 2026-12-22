package main

import (
	"context"
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
)

type drawingProvider struct {
	providers.Provider
	calls int
}

func (p *drawingProvider) GenerateImage(context.Context, providers.ImageRequest) (providers.ImageResponse, error) {
	p.calls++
	return providers.ImageResponse{Image: []byte("x")}, nil
}

type fakeProviders map[string]providers.Provider

func (f fakeProviders) Get(id string) (providers.Provider, error) {
	if p := f[id]; p != nil {
		return p, nil
	}
	return nil, errors.New("no such provider")
}

// TestBuildMediaTool_OffersTheToolOnlyWithABlockAndFollowsAReload — no block,
// no tool; and a provider replaced after boot serves the next picture.
func TestBuildMediaTool_OffersTheToolOnlyWithABlockAndFollowsAReload(t *testing.T) {
	sched := concurrency.NewCallScheduler(nil)
	if tool := buildMediaTool(&config.Config{}, fakeProviders{}, sched, nil); tool != nil {
		t.Fatal("a tool without a media: block")
	}
	first, second := &drawingProvider{}, &drawingProvider{}
	reg := fakeProviders{"local": first}
	cfg := &config.Config{
		Models: map[string]config.ModelRef{"z": {Provider: "local", Model: "z-image", License: "commercial"}},
		Media:  (&config.MediaConfig{Profiles: map[string]config.MediaProfile{"draft": {Model: "z", Makes: "picture"}}}).Resolved(),
	}
	tool := buildMediaTool(cfg, reg, sched, nil)
	if tool == nil {
		t.Fatal("no tool")
	}
	e := tool.Engines["draft"]
	if e.Provider != "local" || e.Model != "z-image" || e.License != "commercial" {
		t.Errorf("engine = %+v", e)
	}
	draw := func() error {
		_, err := e.Images.GenerateImage(context.Background(), providers.ImageRequest{Model: e.Model, Prompt: "x"})
		return err
	}
	if err := draw(); err != nil {
		t.Fatal(err)
	}
	reg["local"] = second
	if err := draw(); err != nil || first.calls != 1 || second.calls != 1 {
		t.Errorf("calls %d and %d, %v; want one each", first.calls, second.calls, err)
	}
	reg["local"] = nil
	if err := draw(); err == nil {
		t.Error("a missing provider made a picture")
	}
}
