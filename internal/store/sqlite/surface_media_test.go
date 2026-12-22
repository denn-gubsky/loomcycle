package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
	"github.com/denn-gubsky/loomcycle/internal/store/storetest"
)

func TestSurfaceMediaContract(t *testing.T) {
	storetest.RunSurfaceMedia(t, func(t *testing.T) (store.Store, func()) {
		s := newTestStore(t)
		return s, func() { _ = s.Close() }
	})
}

// No reader can see a part whose blob is gone, so the rows are counted: a
// dropped, collected, duplicate or released file leaves none behind.
func TestSurfaceMedia_NoPartOutlivesItsFile(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	defer s.Close()
	parts := func(step string, want int) {
		t.Helper()
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM surface_media_parts`).Scan(&n); err != nil || n != want {
			t.Errorf("%s: %d parts %v, want %d", step, n, err, want)
		}
	}
	data := bytes.Repeat([]byte("ab"), store.SurfaceMediaPartSize)
	stage := func() *store.SurfaceMediaStage {
		t.Helper()
		st, err := store.NewSurfaceMediaStage(ctx, s, "t1", int64(len(data)), 1<<30)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Fill(bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		return st
	}
	dropped := stage()
	parts("staged", 2)
	if err := dropped.Drop(); err != nil {
		t.Fatal(err)
	}
	parts("dropped", 0)
	stage()
	if _, _, err := s.SurfaceMediaStageCollect(ctx, time.Now().Add(time.Hour), 10); err != nil {
		t.Fatal(err)
	}
	parts("abandoned and collected", 0)
	var m store.SurfaceMedia
	for range 2 {
		var err error
		if m, err = stage().Commit(store.SurfaceMedia{MediaType: "video/mp4"}); err != nil {
			t.Fatal(err)
		}
		parts("committed", 2)
	}
	if n, _, err := s.SurfaceMediaRelease(ctx, "t1", []string{m.SHA256}); err != nil || n != 1 {
		t.Fatalf("release: %d %v", n, err)
	}
	parts("released", 0)
}

// A database from before media in parts (RFC IR P1) gains the columns, and
// the picture it holds reads as before and part by part.
func TestSurfaceMedia_AStoreFromBeforePartsKeepsItsPictures(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "p1.db")
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE surface_media (
			tenant_id  TEXT    NOT NULL DEFAULT '',
			sha256     TEXT    NOT NULL,
			media_type TEXT    NOT NULL,
			size       INTEGER NOT NULL,
			width      INTEGER NOT NULL DEFAULT 0,
			height     INTEGER NOT NULL DEFAULT 0,
			frames     INTEGER NOT NULL DEFAULT 0,
			data       BLOB    NOT NULL,
			created_at INTEGER NOT NULL,
			PRIMARY KEY(tenant_id, sha256)
		)`,
		`INSERT INTO surface_media (tenant_id, sha256, media_type, size, data, created_at) VALUES ('t1', 'abc', 'image/png', 5, x'0102030405', 1)`,
	} {
		if _, err := seed.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	want := []byte{1, 2, 3, 4, 5}
	if m, err := s.SurfaceMediaGet(ctx, "t1", "abc"); err != nil || !bytes.Equal(m.Data, want) {
		t.Errorf("read whole: %v %v", m.Data, err)
	}
	m, err := s.SurfaceMediaStat(ctx, "t1", "abc")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(store.OpenSurfaceMedia(ctx, s, m)); err != nil || !bytes.Equal(b, want) {
		t.Errorf("read in parts: %v %v", b, err)
	}
}

// firstTxFails is a DB whose first transaction fails; txs counts them.
type firstTxFails struct {
	sqlshared.DB
	txs int
}

func (d *firstTxFails) InTx(ctx context.Context, fn func(sqlshared.Querier) error) error {
	if d.txs++; d.txs == 1 {
		return errors.New("busy")
	}
	return d.DB.InTx(ctx, fn)
}

// A sweep takes a transaction per file, so a batch of long videos never
// holds the one write lock throughout, and a file it cannot delete does not
// keep the ones behind it.
func TestSurfaceMedia_ASweepDeletesEachFileOnItsOwn(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	defer s.Close()
	later := time.Now().Add(time.Hour)
	stage := func(b byte) *store.SurfaceMediaStage {
		t.Helper()
		st, err := store.NewSurfaceMediaStage(ctx, s, "t1", 10, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Fill(bytes.NewReader(bytes.Repeat([]byte{b}, 10))); err != nil {
			t.Fatal(err)
		}
		return st
	}
	for i := range byte(3) {
		if _, err := stage(i).Commit(store.SurfaceMedia{MediaType: "video/mp4"}); err != nil {
			t.Fatal(err)
		}
		stage(10 + i)
	}
	for name, collect := range map[string]func(context.Context, sqlshared.DB, time.Time, int) (int, int64, error){
		"media":  sqlshared.SurfaceMediaCollect,
		"stages": sqlshared.SurfaceMediaStageCollect,
	} {
		db := &firstTxFails{DB: s.shared()}
		if n, freed, err := collect(ctx, db, later, 10); err == nil || n != 2 || freed != 20 || db.txs != 3 {
			t.Errorf("%s: %d removed, %d bytes, %d transactions, %v; want 2, 20, 3 and the failure", name, n, freed, db.txs, err)
		}
		if n, _, err := collect(ctx, s.shared(), later, 10); err != nil || n != 1 {
			t.Errorf("%s, the next sweep: %d %v", name, n, err)
		}
	}
	if n, err := s.SurfaceMediaUsage(ctx, "t1"); err != nil || n != 0 {
		t.Errorf("usage after: %d %v", n, err)
	}
}
