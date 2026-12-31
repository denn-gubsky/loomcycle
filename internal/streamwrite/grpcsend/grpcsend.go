// Package grpcsend ends a gRPC server stream whose client stopped reading, as
// package streamwrite does for an HTTP one.
//
// grpc-go's Send has no deadline. It waits while more than 64 KiB of the
// stream is not yet written to the connection, and the client's flow-control
// window decides when that is. Keepalive does not help: the client's transport
// answers pings whether or not its application reads. Only the end of the
// stream frees a waiting Send, and cancelling a context derived from the
// stream's does not end it; the handler's return does. So Send runs on a
// goroutine of its own, and the handler stops waiting for it at the deadline.
package grpcsend

import (
	"context"
	"log/slog"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/streamwrite"
)

// StreamInterceptor gives every Send of every stream a deadline: timeout, plus
// streamwrite's allowance for a large message. No deadline runs between Sends.
//
// At a missed deadline the Send fails, every later one fails at once, the
// stream's context is cancelled, and the call ends Aborted whatever the
// handler returns: the client is handled as one that disconnected. Chain it
// outside whatever derives a context from the stream's.
func StreamInterceptor(timeout time.Duration) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		ctx, cancel := context.WithCancel(ss.Context())
		defer cancel()
		s := &stream{ServerStream: ss, ctx: ctx, cancel: cancel, timeout: timeout, method: info.FullMethod}
		err := handler(srv, s)
		if s.stalled != nil {
			return s.stalled
		}
		return err
	}
}

// stream is a ServerStream whose SendMsg has a deadline. Like the stream it
// wraps, it takes one SendMsg at a time.
type stream struct {
	grpc.ServerStream
	ctx     context.Context
	cancel  context.CancelFunc
	timeout time.Duration
	method  string
	// ahead is the size of the last message sent. A Send waits only for
	// messages before it, and for no more bytes than the last of them has:
	// that one was let through while there was still room.
	ahead int
	// stalled is set once a Send missed its deadline.
	stalled error
}

func (s *stream) Context() context.Context { return s.ctx }

func (s *stream) SendMsg(m any) error {
	if s.stalled != nil {
		return s.stalled
	}
	sent := make(chan error, 1)
	safego.Go(s.ctx, "grpcsend.send", func() {
		// What the handler gets if SendMsg panics; safego logs the panic.
		err := status.Error(codes.Internal, "internal error")
		defer func() { sent <- err }()
		err = s.ServerStream.SendMsg(m)
	})
	deadline := time.NewTimer(streamwrite.Allowance(s.timeout, s.ahead))
	defer deadline.Stop()
	select {
	case err := <-sent:
		s.ahead = size(m)
		return err
	case <-deadline.C:
	}
	select {
	case err := <-sent: // both at once: it was sent
		s.ahead = size(m)
		return err
	default:
	}
	// The goroutine stays in SendMsg until the handler returns.
	s.stalled = status.Error(codes.Aborted, "the client stopped reading; its stream is ended")
	slog.WarnContext(s.ctx, "grpc: the client stopped reading; its stream is ended", "method", s.method)
	s.cancel()
	return s.stalled
}

func size(m any) int {
	if p, ok := m.(proto.Message); ok {
		return proto.Size(p)
	}
	return 0
}
