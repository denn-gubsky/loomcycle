package http

import (
	"context"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/transcribe/openaiaudio"
)

// FileSTT builds what the File tool needs to transcribe recordings (RFC FG)
// from the operator's transcription block: the openai-audio engine on this
// server's provider registry, and the usage ledger. nil when speech-to-text is
// off. Built once at boot, as FileOCR is: a change to the block takes a
// restart, while the models: alias, the providers and the pricing table it
// reads stay live.
func (s *Server) FileSTT() (*builtin.FileSTT, error) {
	t := s.cfg().Transcription.Resolved()
	if !t.STTEnabled() {
		return nil, nil
	}
	if t.STT.Engine != config.STTEngineOpenAIAudio {
		return nil, errors.New("transcription.stt: only the openai-audio engine is built")
	}
	engine, err := openaiaudio.New(openaiaudio.Options{
		Config:   *t.STT,
		Resolve:  s.ResolveSTTModel,
		Provider: s.providerForCaller,
	})
	if err != nil {
		return nil, err
	}
	return &builtin.FileSTT{Config: t, Engine: engine, Ledger: transcriptionLedger{s: s}}, nil
}

// providerForCaller is providerFor in the tenant of the run or call on ctx.
func (s *Server) providerForCaller(ctx context.Context, id string) (providers.Provider, error) {
	return s.providerFor(ctx, tools.RunIdentity(ctx).TenantID, id)
}

// ResolveSTTModel names the provider and concrete model of the speech-to-text
// alias, as the tenant on ctx has it. The provider is the alias's, not a tier's:
// a run restricted from the operator's key is still refused at the driver
// unless its tenant holds a key of its own.
func (s *Server) ResolveSTTModel(ctx context.Context) (string, string, error) {
	stt := s.cfg().Transcription.STT
	if stt == nil {
		return "", "", errors.New("speech-to-text is not configured")
	}
	models, err := s.audioModels(ctx, stt.Model)
	if err != nil {
		return "", "", err
	}
	ref, ok := models.Config.Models[stt.Model]
	if !ok || ref.Model == "" {
		return "", "", fmt.Errorf("transcription.stt.model %q is not a models: alias naming a model", stt.Model)
	}
	if ref.Stored {
		return ref.Provider, ref.Model, s.askStoredModelUse(ctx, ref)
	}
	return stt.Provider, ref.Model, nil
}

// askStoredModelUse asks `use model:` of a speech or transcription model a stored
// layer chose. One the yaml names was never asked about, and a deployment without
// layers is not to change: there the operator chose both the model and the rule.
func (s *Server) askStoredModelUse(ctx context.Context, ref config.ModelRef) error {
	if !ref.Stored || reportOnlyResolution(ctx) {
		return nil
	}
	return s.askPinnedModelUse(ctx, ref.Model)
}

// audioModels is the configuration of the tenant on ctx, for a speech or
// transcription alias it can use. A broken one is refused with the reason and
// never sent to the operator's model instead (RFC IU §4.4).
func (s *Server) audioModels(ctx context.Context, alias string) (*modelconfig.Effective, error) {
	models, err := s.tenantModels(ctx, tools.RunIdentity(ctx).TenantID)
	if err != nil {
		return nil, err
	}
	return models, invalidModels(models.ModelProblem("", alias))
}
