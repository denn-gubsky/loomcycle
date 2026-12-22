package providers

import "context"

// AudioGenerator is a driver that makes sounds or music from a prompt (RFC IT). One
// request makes one file. What ImageGenerator says of keys, of repeats and of
// reaching it through As holds here too; the lane wrapper is
// lanegate.WrapAudioGenerator.
type AudioGenerator interface {
	GenerateAudio(ctx context.Context, req GenerateAudioRequest) (GenerateAudioResponse, error)
}

// GenerateAudioRequest is one sound or piece of music to make.
type GenerateAudioRequest struct {
	// Model is the concrete model id the endpoint serves.
	Model  string
	Prompt string
	// Seconds is the length asked for. The caller reads the real one from the
	// bytes.
	Seconds float64
	// Instrumental asks for music with no voice.
	Instrumental bool
	// Seed is sent where the endpoint takes one. nil = none.
	Seed *int64
}

// GenerateAudioResponse is the engine's file as it came, bounded and not parsed, and
// whose key paid. With ErrGenerationUnknown the key is set.
type GenerateAudioResponse struct {
	Audio []byte
	// SeedSent reports that Seed went out with the request.
	SeedSent bool
	// Usage is the tokens the engine reported, nil for none. All of the output
	// is in TextOutput.
	Usage *ImageUsage
	// CredentialSource and CredentialScopeID are as on ImageResponse.
	CredentialSource  string
	CredentialScopeID string
}

// MaxGeneratedAudioBytes bounds one file an engine returns: over four minutes
// of 16-bit stereo WAV at 48 kHz. More is an error, never a silent cut.
const MaxGeneratedAudioBytes = 48 << 20
