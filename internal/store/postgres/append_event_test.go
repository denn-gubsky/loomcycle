package postgres

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// queryCounter counts the statements a pool sends.
type queryCounter struct{ n atomic.Int64 }

func (c *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}
func (c *queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Every event of every run takes this path before a client sees it, so a
// second statement doubles what a streamed answer costs the database.
func TestAppendEvent_IsOneStatement(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s := fix.store.(*Store)
	ctx := context.Background()
	sess, run := finishedRun(t, s)

	cfg, err := pgxpool.ParseConfig(fix.storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	var count queryCounter
	cfg.ConnConfig.Tracer = &count
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	plain := s.pool
	s.pool = traced
	defer func() { s.pool = plain }()

	payload := `{"type":"text","text":"hi"}`
	if err := s.AppendEvent(ctx, run.ID, "text", []byte(payload)); err != nil {
		t.Fatal(err)
	}
	if n := count.n.Load(); n != 1 {
		t.Errorf("AppendEvent sent %d statements, want 1", n)
	}
	evs, err := s.GetTranscript(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].RunID != run.ID || evs[0].SessionID != sess.ID || evs[0].Type != "text" || string(evs[0].Payload) != payload || evs[0].Timestamp.IsZero() {
		t.Errorf("stored events = %+v", evs)
	}

	var nf *store.ErrNotFound
	if err := s.AppendEvent(ctx, "r_nope", "text", []byte(payload)); !errors.As(err, &nf) || nf.Kind != "run" || nf.ID != "r_nope" {
		t.Errorf("append to an unknown run = %v, want ErrNotFound for the run", err)
	}
}
