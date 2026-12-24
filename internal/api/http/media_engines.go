package http

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lanegate"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// MediaModels is the Media tool's view of the stored model configuration.
func (s *Server) MediaModels() builtin.MediaModels {
	s.media.own.size = lanegate.FloorCap
	return mediaModels{s}
}

type mediaModels struct{ s *Server }

func (m mediaModels) MediaEngine(ctx context.Context, alias string, calling bool) (builtin.MediaEngine, bool, error) {
	tenant := tools.RunIdentity(ctx).TenantID
	models, err := m.s.tenantModels(ctx, tenant)
	if err != nil {
		return builtin.MediaEngine{}, false, fmt.Errorf("%w: %w", builtin.ErrMediaModelUnreadable, err)
	}
	return m.s.mediaEngine(ctx, models, tenant, alias, calling)
}

// mediaEngine is the engine behind a media profile's alias under models,
// tenant's configuration, where a stored layer chose it. false is the YAML's own,
// which the tool holds from boot. A broken entry is an error, and never the
// operator's model instead (RFC IU §4.4).
func (s *Server) mediaEngine(ctx context.Context, models *modelconfig.Effective, tenant, alias string, calling bool) (builtin.MediaEngine, bool, error) {
	var none builtin.MediaEngine
	if err := models.ModelProblem("", alias); err != nil {
		return none, false, invalidModels(err)
	}
	ref := models.Config.Models[alias]
	_, own, err := models.Own(ref.Provider)
	if err != nil {
		return none, false, invalidModels(err)
	}
	if !ref.Stored {
		return none, false, nil
	}
	if calling {
		if err := s.askStoredModelUse(ctx, ref); err != nil {
			var denied *errACLDenied
			if errors.As(err, &denied) {
				return none, false, fmt.Errorf("%w: %w", builtin.ErrMediaModelDenied, err)
			}
			return none, false, err
		}
	}
	e := builtin.MediaEngine{Provider: ref.Provider, Model: ref.Model, Stored: true, Own: own}
	if own {
		g := ownGenerator{s: s, tenant: tenant, id: ref.Provider}
		if ref.Kind == config.ModelKindAudioGenerator {
			e.Sounds = g
		} else {
			e.Images = g
		}
		return e, true, nil
	}
	if ref.Kind == config.ModelKindAudioGenerator {
		e.Sounds = s.media.sounds(s, ref.Provider)
	} else {
		e.Images = s.media.images(s, ref.Provider)
	}
	return e, true, nil
}

// mediaLanes are the call lanes of the operator's providers that generate media
// for a stored alias: one for each provider and kind, shared by every tenant,
// since the built-in bound of a lane is its wrapper's own.
type mediaLanes struct {
	mu    sync.Mutex
	image map[string]providers.ImageGenerator
	sound map[string]providers.AudioGenerator

	// own bounds the calls of tenants to their own providers, each tenant apart:
	// one endpoint that hangs holds up nobody else.
	own ownQueues
}

func (l *mediaLanes) images(s *Server, id string) providers.ImageGenerator {
	l.mu.Lock()
	defer l.mu.Unlock()
	if g := l.image[id]; g != nil {
		return g
	}
	if l.image == nil {
		l.image = map[string]providers.ImageGenerator{}
	}
	for _, e := range s.mediaTool().Engines { // the YAML's profiles have made one
		if e.Provider == id && e.Images != nil {
			l.image[id] = e.Images
			return e.Images
		}
	}
	l.image[id] = lanegate.WrapImageGenerator(id, tenantGenerator{s, id}, s.callSched, s.mediaTimeout())
	return l.image[id]
}

func (l *mediaLanes) sounds(s *Server, id string) providers.AudioGenerator {
	l.mu.Lock()
	defer l.mu.Unlock()
	if g := l.sound[id]; g != nil {
		return g
	}
	if l.sound == nil {
		l.sound = map[string]providers.AudioGenerator{}
	}
	for _, e := range s.mediaTool().Engines {
		if e.Provider == id && e.Sounds != nil {
			l.sound[id] = e.Sounds
			return e.Sounds
		}
	}
	l.sound[id] = lanegate.WrapAudioGenerator(id, tenantGenerator{s, id}, s.callSched, s.mediaTimeout())
	return l.sound[id]
}

// mediaTimeout bounds one call of an engine.
func (s *Server) mediaTimeout() time.Duration {
	return time.Duration(s.mediaTool().Config.TimeoutSeconds) * time.Second
}

// tenantGenerator generates on provider id as the tenant on ctx has it, looked
// up at each call: a rebuilt provider serves the next one.
type tenantGenerator struct {
	s  *Server
	id string
}

func (g tenantGenerator) GenerateImage(ctx context.Context, req providers.ImageRequest) (providers.ImageResponse, error) {
	p, err := g.s.providerForCaller(ctx, g.id)
	if err != nil {
		return providers.ImageResponse{}, err
	}
	gen, ok := providers.As[providers.ImageGenerator](p)
	if !ok {
		return providers.ImageResponse{}, fmt.Errorf("provider %q makes no pictures", g.id)
	}
	return gen.GenerateImage(ctx, req)
}

func (g tenantGenerator) GenerateAudio(ctx context.Context, req providers.GenerateAudioRequest) (providers.GenerateAudioResponse, error) {
	p, err := g.s.providerForCaller(ctx, g.id)
	if err != nil {
		return providers.GenerateAudioResponse{}, err
	}
	gen, ok := providers.As[providers.AudioGenerator](p)
	if !ok {
		return providers.GenerateAudioResponse{}, fmt.Errorf("provider %q makes no sounds", g.id)
	}
	return gen.GenerateAudio(ctx, req)
}

// ownGenerator is tenantGenerator for a tenant's own provider, in that tenant's
// queue.
type ownGenerator struct {
	s          *Server
	tenant, id string
}

// take waits for a slot and then starts the time a call may take.
func (g ownGenerator) take(ctx context.Context) (context.Context, func(), error) {
	release, err := g.s.media.own.take(ctx, g.tenant)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, g.s.mediaTimeout())
	return ctx, func() { cancel(); release() }, nil
}

func (g ownGenerator) GenerateImage(ctx context.Context, req providers.ImageRequest) (providers.ImageResponse, error) {
	ctx, done, err := g.take(ctx)
	if err != nil {
		return providers.ImageResponse{}, err
	}
	defer done()
	return tenantGenerator{g.s, g.id}.GenerateImage(ctx, req)
}

func (g ownGenerator) GenerateAudio(ctx context.Context, req providers.GenerateAudioRequest) (providers.GenerateAudioResponse, error) {
	ctx, done, err := g.take(ctx)
	if err != nil {
		return providers.GenerateAudioResponse{}, err
	}
	defer done()
	return tenantGenerator{g.s, g.id}.GenerateAudio(ctx, req)
}
