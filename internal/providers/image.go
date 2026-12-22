package providers

import (
	"context"
	"errors"
)

// ImageGenerator is a driver that makes pictures, or SVG drawings, from a
// prompt (RFC IT). One request makes one picture: a caller that wants several
// calls again.
//
// The call resolves its key exactly as a chat call of the same driver does: a
// tenant's or user's own credential for the driver's key name overrides the
// operator's, and a run restricted from the operator's key is refused with
// ErrOperatorKeyForbidden rather than sent on it.
//
// A call costs money whether or not its answer arrives, so a driver never
// repeats one that may have been served: it returns ErrGenerationUnknown.
//
// The registry hands drivers out wrapped, so reach this through As, never a
// type assertion. As also passes the provider's lanes by: go through
// lanegate.WrapImageGenerator.
type ImageGenerator interface {
	GenerateImage(ctx context.Context, req ImageRequest) (ImageResponse, error)
}

// ErrGenerationUnknown: the request went out and no usable answer came back
// (a timeout, a lost connection, a gateway's 502 or 504, an answer that does
// not read). The engine may have made the file and billed it, so the call is
// not repeated without someone deciding to.
var ErrGenerationUnknown = errors.New("generation outcome unknown")

// ErrGenerationTooLarge goes with ErrGenerationUnknown for an answer over the
// size limit.
var ErrGenerationTooLarge = errors.New("the answer is too large")

// GenerationRefusedError is an engine declining a request under its own
// content policy. Reason is the engine's text: untrusted.
type GenerationRefusedError struct{ Reason string }

func (e *GenerationRefusedError) Error() string { return "the engine refused the request: " + e.Reason }

// ImageRequest is one picture to make. The caller has checked it against what
// the operator says the model can do.
type ImageRequest struct {
	// Model is the concrete model id the endpoint serves.
	Model  string
	Prompt string
	// Width and Height are the pixels asked for. An engine may answer with
	// another size; the caller reads the real one from the bytes.
	Width, Height int
	// Vector asks for an SVG drawing: anything else is no answer. A driver that
	// makes none refuses the request before it is sent.
	Vector bool
	// Transparent asks for a real alpha channel.
	Transparent bool
	// Seed is sent where the endpoint takes one. nil = none.
	Seed *int64
	// References are pictures for the engine to work from.
	References []ImageReference
}

// ImageReference is a picture sent along, already checked and stripped.
type ImageReference struct {
	MediaType string
	Data      []byte
}

// ImageResponse is the engine's picture as it came, bounded and not parsed,
// what it reported for billing, and whose key paid. With ErrGenerationUnknown
// the key is set, and Usage if the engine reported one, so a call that may have
// been billed can be charged. A GenerationRefusedError with Usage was billed.
type ImageResponse struct {
	Image []byte
	// SeedSent reports that Seed went out with the request. When it did not,
	// the seed says nothing about the picture.
	SeedSent bool
	// Usage is nil when the engine reported none.
	Usage *ImageUsage
	// CredentialSource is "operator", or the scope of the run's own
	// credential ("tenant", "user", "agent"); CredentialScopeID names its
	// owner.
	CredentialSource  string
	CredentialScopeID string
}

// ImageUsage is the tokens an engine reported, split by what they were.
type ImageUsage struct {
	TextInput, ImageInput   int
	TextOutput, ImageOutput int
}

// MaxImageResponseBytes bounds one picture an engine returns. A 4K PNG is
// around half of it. More is an error, never a silent cut.
const MaxImageResponseBytes = 48 << 20
