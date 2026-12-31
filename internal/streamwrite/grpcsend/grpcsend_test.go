package grpcsend

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// inSend counts the Sends of the real stream that have not returned.
type inSend struct {
	grpc.ServerStream
	n *atomic.Int64
}

func (s inSend) SendMsg(m any) error {
	s.n.Add(1)
	defer s.n.Add(-1)
	return s.ServerStream.SendMsg(m)
}

// serve runs handler as the server-streaming method /t.T/<name> of a real
// server on a loopback port, and returns a client connection to it and the
// count of Sends in progress. The client's window is a fixed 64 KiB, so what
// it does not read stays on the server.
func serve(t *testing.T, timeout time.Duration, handlers map[string]func(grpc.ServerStream) error) (*grpc.ClientConn, *atomic.Int64) {
	t.Helper()
	var sending atomic.Int64
	count := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
		return h(srv, inSend{ss, &sending})
	}
	desc := &grpc.ServiceDesc{ServiceName: "t.T", HandlerType: (*any)(nil)}
	for name, h := range handlers {
		desc.Streams = append(desc.Streams, grpc.StreamDesc{StreamName: name, ServerStreams: true,
			Handler: func(_ any, ss grpc.ServerStream) error { return h(ss) }})
	}
	gs := grpc.NewServer(grpc.ChainStreamInterceptor(count, StreamInterceptor(timeout)))
	gs.RegisterService(desc, struct{}{})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = gs.Serve(lis) }()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithInitialWindowSize(64<<10), grpc.WithInitialConnWindowSize(1<<20))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gs.Stop)
	t.Cleanup(func() { _ = conn.Close() })
	return conn, &sending
}

func open(t *testing.T, conn *grpc.ClientConn, name string) grpc.ClientStream {
	t.Helper()
	cs, err := conn.NewStream(t.Context(), &grpc.StreamDesc{ServerStreams: true}, "/t.T/"+name, grpc.WaitForReady(true))
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.SendMsg(wrapperspb.Bytes(nil)); err != nil {
		t.Fatal(err)
	}
	if err := cs.CloseSend(); err != nil {
		t.Fatal(err)
	}
	return cs
}

// numbered is a message of n bytes that opens with i.
func numbered(i, n int) *wrapperspb.BytesValue {
	return wrapperspb.Bytes(append(binary.BigEndian.AppendUint32(nil, uint32(i)), bytes.Repeat([]byte("x"), n-4)...))
}

// readAll reads cs to its end, pausing before each message, and checks that
// want messages came, in order.
func readAll(t *testing.T, cs grpc.ClientStream, want int, pause time.Duration) {
	t.Helper()
	for i := 0; ; i++ {
		time.Sleep(pause)
		m := new(wrapperspb.BytesValue)
		if err := cs.RecvMsg(m); errors.Is(err, io.EOF) {
			if i != want {
				t.Fatalf("got %d messages, want %d", i, want)
			}
			return
		} else if err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
		if got := int(binary.BigEndian.Uint32(m.Value)); got != i {
			t.Fatalf("message %d is number %d", i, got)
		}
	}
}

// A client whose connection is alive and which does not read its stream ends
// that stream at the deadline: its context, its handler, and the Send that was
// waiting. Another call on the same connection is served all the while.
func TestStreamInterceptor_ClientThatStopsReadingEndsTheStream(t *testing.T) {
	const timeout = time.Second
	type outcome struct {
		err, later, ctx error
		stalled         time.Duration
	}
	got := make(chan outcome, 1)
	conn, sending := serve(t, timeout, map[string]func(grpc.ServerStream) error{
		"Flood": func(ss grpc.ServerStream) error {
			var o outcome
			var began time.Time
			for i := 0; o.err == nil; i++ {
				began = time.Now()
				o.err = ss.SendMsg(numbered(i, 4<<10)) // small, so its allowance adds little
			}
			o.stalled = time.Since(began)
			o.later = ss.SendMsg(numbered(0, 4))
			o.ctx = ss.Context().Err()
			got <- o
			return nil // the call must not read as a success all the same
		},
		"One": func(ss grpc.ServerStream) error { return ss.SendMsg(numbered(0, 4)) },
	})
	flood := open(t, conn, "Flood")
	readAll(t, open(t, conn, "One"), 1, 0)

	select {
	case o := <-got:
		if status.Code(o.err) != codes.Aborted || !errors.Is(o.later, o.err) {
			t.Errorf("the Send and the one after it returned %v and %v, want the same Aborted", o.err, o.later)
		}
		if !errors.Is(o.ctx, context.Canceled) {
			t.Errorf("the stream's context is %v, want cancelled", o.ctx)
		}
		if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") != "1" && o.stalled > 10*timeout {
			t.Errorf("the Send gave up after %v, want about %v", o.stalled, timeout)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the Send is still blocked on a client that stopped reading")
	}
	for deadline := time.Now().Add(10 * time.Second); sending.Load() != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the waiting Send outlived its handler")
		}
	}
	readAll(t, open(t, conn, "One"), 1, 0)
	// A client that reads again gets what was sent, and why there is no more.
	for {
		if err := flood.RecvMsg(new(wrapperspb.BytesValue)); err != nil {
			if status.Code(err) != codes.Aborted {
				t.Errorf("the client's stream ended with %v, want Aborted", err)
			}
			return
		}
	}
}

// A client that reads slowly gets every message in order, though the whole
// takes longer than one Send may (2 s here, its allowance included): each has
// a deadline of its own, not a share of the stream's.
func TestStreamInterceptor_SlowReaderGetsEveryMessage(t *testing.T) {
	const timeout, messages = time.Second, 100
	conn, _ := serve(t, timeout, map[string]func(grpc.ServerStream) error{
		"Slow": func(ss grpc.ServerStream) error {
			for i := range messages {
				if err := ss.SendMsg(numbered(i, 16<<10)); err != nil {
					return err
				}
			}
			return nil
		},
	})
	readAll(t, open(t, conn, "Slow"), messages, 50*time.Millisecond)
}

// The Send after a large message waits for that message, so it gets the time
// the message's size allows.
func TestStreamInterceptor_LargeMessageGetsLonger(t *testing.T) {
	const timeout = time.Second
	conn, _ := serve(t, timeout, map[string]func(grpc.ServerStream) error{
		"Large": func(ss grpc.ServerStream) error {
			if err := ss.SendMsg(numbered(0, 1<<20)); err != nil {
				return err
			}
			return ss.SendMsg(numbered(1, 4))
		},
	})
	readAll(t, open(t, conn, "Large"), 2, 2*timeout)
}

// A stream quiet for longer than the deadline is not cut.
func TestStreamInterceptor_QuietStreamOutlivesTheDeadline(t *testing.T) {
	const timeout = time.Second
	conn, _ := serve(t, timeout, map[string]func(grpc.ServerStream) error{
		"Quiet": func(ss grpc.ServerStream) error {
			for i := range 2 {
				if err := ss.SendMsg(numbered(i, 4)); err != nil {
					return err
				}
				time.Sleep(2 * timeout)
			}
			return ss.Context().Err()
		},
	})
	readAll(t, open(t, conn, "Quiet"), 2, 0)
}

// A panic in Send reaches the handler as an error at once, not as a client
// that stopped reading.
func TestStream_PanicInSendIsInternal(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &stream{ServerStream: panicStream{}, ctx: ctx, cancel: cancel, timeout: time.Hour}
	if err := s.SendMsg(nil); status.Code(err) != codes.Internal {
		t.Errorf("SendMsg = %v, want Internal", err)
	}
}

type panicStream struct{ grpc.ServerStream }

func (panicStream) SendMsg(any) error { panic("a bug") }
