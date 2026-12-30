package connector

import "context"

// StreamReauth authenticates a stream's own credential again, as a new call
// presenting it would be, and returns ctx carrying the caller with its CURRENT
// rights. An error means the credential no longer admits the stream.
type StreamReauth func(ctx context.Context) (context.Context, error)

type streamReauthKey struct{}

// WithStreamReauth gives a long-lived read (StreamRunEvents) the means to
// check its caller again while it runs. A transport sets it for a call that
// presented a credential; without it (open mode, an in-process caller) there
// is no credential to outlive and nothing is re-checked.
func WithStreamReauth(ctx context.Context, fn StreamReauth) context.Context {
	return context.WithValue(ctx, streamReauthKey{}, fn)
}

// StreamReauthFrom returns the re-check set by WithStreamReauth, or nil.
func StreamReauthFrom(ctx context.Context) StreamReauth {
	fn, _ := ctx.Value(streamReauthKey{}).(StreamReauth)
	return fn
}
