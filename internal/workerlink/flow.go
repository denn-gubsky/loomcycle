package workerlink

import "google.golang.org/grpc"

// The worker endpoint's HTTP/2 flow-control windows (RFC GW §8), on both
// ends. They bound what one stream, and one worker's connection, can have in
// flight unread: a slow reader on either side holds at most this much of
// the other's data. A static window also turns off gRPC's bandwidth-delay
// estimate, which would otherwise grow a busy connection's window to 16 MiB.
const (
	StreamWindow = 1 << 20
	ConnWindow   = 8 << 20
)

// MaxStreamsPerConn bounds the streams one connection to the worker endpoint
// (and the local worker's socket) carries at once; gRPC's own default has
// none, so a client holding a worker token could make the core keep a
// handler per stream it opens (review finding G-1). A well-behaved worker's
// connection carries its Attach, at most 32 idle and 64 extra Op streams and
// its requests out, which the workspace dispatcher bounds at 512; a
// conversion worker's carries at most 64 slots. A client past the bound
// waits for a stream to end; nothing is refused.
const MaxStreamsPerConn = 1024

// ServerOptions are the options the worker endpoint's gRPC server is built
// with.
func ServerOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.InitialWindowSize(StreamWindow),
		grpc.InitialConnWindowSize(ConnWindow),
		grpc.MaxConcurrentStreams(MaxStreamsPerConn),
	}
}

// DialOptions are the flow-control options a worker dials the endpoint with;
// the caller adds the transport credentials.
func DialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithInitialWindowSize(StreamWindow),
		grpc.WithInitialConnWindowSize(ConnWindow),
	}
}
