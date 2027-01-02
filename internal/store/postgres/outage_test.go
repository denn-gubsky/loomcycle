package postgres

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// flakyLink stands between a store and Postgres, as a network that breaks.
type flakyLink struct {
	net.Listener
	to string

	mu    sync.Mutex
	down  bool
	cutAt []byte // the next statement carrying this is answered, and the answer lost
	cuts  int
	conns map[net.Conn]bool
}

func newFlakyLink(t *testing.T, to string) *flakyLink {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &flakyLink{Listener: ln, to: to, conns: map[net.Conn]bool{}}
	t.Cleanup(func() { _ = ln.Close(); l.setDown(true) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go l.serve(c)
		}
	}()
	return l
}

func (l *flakyLink) setDown(down bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = down
	if down {
		for c := range l.conns {
			_ = c.Close()
		}
	}
}

func (l *flakyLink) serve(client net.Conn) {
	defer client.Close()
	server, err := net.Dial("tcp", l.to)
	if err != nil {
		return
	}
	defer server.Close()
	l.mu.Lock()
	if l.down {
		l.mu.Unlock()
		return
	}
	l.conns[client], l.conns[server] = true, true
	l.mu.Unlock()

	var lose sync.Mutex
	losing := false
	go func() {
		defer client.Close()
		defer server.Close()
		buf := make([]byte, 64<<10)
		for {
			n, err := server.Read(buf)
			if err != nil {
				return
			}
			lose.Lock()
			lost := losing
			lose.Unlock()
			if lost { // the statement has been committed by the time it is answered
				return
			}
			if _, err := client.Write(buf[:n]); err != nil {
				return
			}
		}
	}()
	buf := make([]byte, 64<<10)
	for {
		n, err := client.Read(buf)
		if err != nil {
			return
		}
		l.mu.Lock()
		if len(l.cutAt) > 0 && bytes.Contains(buf[:n], l.cutAt) {
			l.cutAt = nil
			l.cuts++
			lose.Lock()
			losing = true
			lose.Unlock()
		}
		l.mu.Unlock()
		if _, err := server.Write(buf[:n]); err != nil {
			return
		}
	}
}

// What a run streams while Postgres restarts is stored once it is back: every
// event, once, in order.
func TestAppendEvent_OutlivesADatabaseThatIsAway(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	u, err := url.Parse(fix.storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	link := newFlakyLink(t, u.Host)
	u.Host = link.Addr().String()
	s, err := Open(t.Context(), Config{DSN: u.String()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sess, err := s.CreateSession(t.Context(), "t", "a", "u")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRun(t.Context(), sess.ID, store.RunIdentity{AgentID: "a_outage"})
	if err != nil {
		t.Fatal(err)
	}
	add := func(text string) {
		t.Helper()
		if err := s.AppendEvent(t.Context(), run.ID, "text", []byte(text)); err != nil {
			t.Errorf("%s: %v", text, err)
		}
	}
	add("before")
	link.setDown(true)
	back := time.AfterFunc(time.Second, func() { link.setDown(false) })
	defer back.Stop()
	add("while it is away")

	link.mu.Lock()
	link.cutAt = []byte("its answer was lost")
	link.mu.Unlock()
	add("its answer was lost")
	link.mu.Lock()
	cuts := link.cuts
	link.mu.Unlock()
	if cuts != 1 {
		t.Fatalf("the link lost %d answers, want 1: nothing was tested", cuts)
	}
	add("after")

	rows, err := fix.store.GetTranscript(t.Context(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, string(r.Payload))
	}
	if want := "before|while it is away|its answer was lost|after"; strings.Join(got, "|") != want {
		t.Errorf("stored %q, want %q", strings.Join(got, "|"), want)
	}
}

func TestWaitOutOutage_StopsWhenWaitingCannotHelp(t *testing.T) {
	starting := &pgconn.PgError{Code: "57P03"}
	for name, c := range map[string]struct {
		err   error
		limit time.Duration // of the caller, 0 for none
		tries int           // -1: more than one
		took  time.Duration // at most
	}{
		"a statement's own error": {err: &pgconn.PgError{Code: "23505"}, tries: 1},
		"a closed pool":           {err: errors.New("closed pool"), tries: 1},
		"a caller that gives up":  {err: starting, limit: 3 * time.Second, tries: -1, took: 3 * time.Second},
		"a database that is gone": {err: starting, tries: -1, took: time.Minute},
		"a broken connection":     {err: io.ErrUnexpectedEOF, tries: -1, took: time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if c.limit > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, c.limit)
					defer cancel()
				}
				start, tries := time.Now(), 0
				err := waitOutOutage(ctx, time.Minute, func() error { tries++; return c.err }, func() (bool, error) { return false, nil })
				if !errors.Is(err, c.err) {
					t.Errorf("err = %v, want %v", err, c.err)
				}
				if took := time.Since(start); took > c.took || took < c.took-outageMaxDelay {
					t.Errorf("gave up after %v, want about %v", took, c.took)
				}
				if (c.tries > 0 && tries != c.tries) || (c.tries < 0 && tries < 2) {
					t.Errorf("%d tries, want %d", tries, c.tries)
				}
			})
		})
	}
}
