package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

// fakeSqlMem answers each scope, by id, with a fixed error.
type fakeSqlMem struct {
	export, restore map[string]error
	dumps           map[string]*sqlmem.ScopeDump
	ids             []string
	slow            time.Duration
}

func (f *fakeSqlMem) Tier() string { return "sqlite" }

func (f *fakeSqlMem) ListScopes(context.Context) ([]sqlmem.ScopeKey, error) {
	var out []sqlmem.ScopeKey
	for _, id := range f.ids {
		out = append(out, sqlmem.ScopeKey{Tenant: "t", Scope: "agent", ScopeID: id})
	}
	return out, nil
}

func (f *fakeSqlMem) ExportScope(_ context.Context, k sqlmem.ScopeKey) (*sqlmem.ScopeDump, error) {
	d := f.dumps[k.ScopeID]
	if d == nil {
		d = &sqlmem.ScopeDump{}
	}
	return d, f.export[k.ScopeID]
}

func (f *fakeSqlMem) RestoreScope(ctx context.Context, k sqlmem.ScopeKey, _ *sqlmem.ScopeDump) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(f.slow):
	}
	return f.restore[k.ScopeID]
}

func reasons(res RestoreResult) string {
	var out []string
	for _, e := range res.SqlMemSkipped {
		out = append(out, e.ScopeID+"="+e.Reason)
	}
	return strings.Join(out, " ")
}

func captureLog(t *testing.T) *strings.Builder {
	t.Helper()
	var b strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &b
}

// Every scope of a snapshot is counted once, whatever became of it.
func TestRestore_SqlMemEveryScopeIsAccountedFor(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newTestStore(t)
	defer cleanup()
	src := &fakeSqlMem{ids: []string{"ok", "rows", "broken", "half", "slow", "inf"},
		export: map[string]error{"slow": fmt.Errorf("%w after 2m0s", sqlmem.ErrExportStopped)},
		dumps: map[string]*sqlmem.ScopeDump{
			"ok":  {LeftOut: []string{"2 view(s)"}},
			"inf": {Tables: []sqlmem.TableDump{{Name: "v", Columns: []string{"x"}, Rows: [][]any{{math.Inf(1)}}}}},
		}}
	captured, err := CaptureReport(ctx, s, CaptureOptions{SqlMem: src})
	if err != nil {
		t.Fatalf("one scope stopped the capture: %v", err)
	}
	for _, want := range []string{"t/agent/slow is NOT in this snapshot", "t/agent/inf is NOT in this snapshot", "t/agent/ok: captured without 2 view(s)"} {
		if !warningsContain(captured.Warnings, want) {
			t.Errorf("capture warnings = %q, want %q", captured.Warnings, want)
		}
	}

	s2, cleanup2 := newTestStore(t)
	defer cleanup2()
	log := captureLog(t)
	res, err := Restore(ctx, s2, captured.JSON, RestoreOptions{SqlMem: &fakeSqlMem{restore: map[string]error{
		"rows":   &sqlmem.RestoreSkippedError{Tables: []sqlmem.SkippedTable{{Name: "a\nb", Reason: sqlmem.SkipColumnsDiffer}}},
		"broken": fmt.Errorf("restore: %w", &pgconn.PgError{Code: "22P02", TableName: "people", Message: `invalid input syntax for type integer: "a private row"`}),
		"half":   fmt.Errorf("stopped: %w", &sqlmem.RestorePartialError{Err: errors.New("disk full")}),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := reasons(res), "slow=not_in_snapshot inf=not_in_snapshot rows=rows_in_the_way broken=failed half=partly_written"; got != want {
		t.Errorf("not restored = %q, want %q", got, want)
	}
	if res.SqlMemScopesRestored != 1 || res.SqlMemScopesSkipped != 3 || res.SqlMemScopesFailed != 2 {
		t.Errorf("restored %d, skipped %d, failed %d; want 1, 3, 2", res.SqlMemScopesRestored, res.SqlMemScopesSkipped, res.SqlMemScopesFailed)
	}
	for _, want := range []string{
		"t/agent/ok: restored without 2 view(s)",
		`t/agent/rows: NOT restored, nothing in it was changed; these tables lack a column of the snapshot's: "a\nb"`,
		"t/agent/broken: FAILED, nothing in it was changed: restore: : invalid input syntax",
		"t/agent/half: FAILED and may be partly written",
	} {
		if !warningsContain(res.Warnings, want) {
			t.Errorf("warnings = %q, want %q", res.Warnings, want)
		}
	}
	if n := strings.Count(log.String(), "a SQL Memory scope was not restored"); n != 5 {
		t.Errorf("%d log lines, want one for each of the 5 scopes:\n%s", n, log)
	}
	// The engine's text can quote a tenant's row: the answer has it, the log does not.
	if strings.Contains(log.String(), "a private row") || strings.Contains(log.String(), "disk full") {
		t.Errorf("the log quotes an error's text:\n%s", log)
	}
	if !strings.Contains(log.String(), "scope_id=broken reason=failed code=22P02 table=people") {
		t.Errorf("the log does not name the failure:\n%s", log)
	}
}

// A section skipped whole counts its scopes, on a host of the other tier and on
// one without SQL Memory.
func TestRestore_SqlMemASkippedSectionCountsItsScopes(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newTestStore(t)
	defer cleanup()
	_, raw, err := Capture(ctx, s, CaptureOptions{SqlMem: &fakeSqlMem{ids: []string{"a", "b"}}})
	if err != nil {
		t.Fatal(err)
	}
	for want, opts := range map[string]RestoreOptions{
		"a=sqlmem_off b=sqlmem_off": {},
		"a=wrong_tier b=wrong_tier": {SqlMem: pgTier{&fakeSqlMem{}}},
	} {
		s2, cleanup2 := newTestStore(t)
		defer cleanup2()
		res, err := Restore(ctx, s2, raw, opts)
		if err != nil {
			t.Fatal(err)
		}
		if got := reasons(res); got != want || res.SqlMemScopesSkipped != 2 || res.SqlMemScopesFailed != 0 {
			t.Errorf("not restored = %q (%d skipped), want %q", got, res.SqlMemScopesSkipped, want)
		}
	}
}

type pgTier struct{ *fakeSqlMem }

func (pgTier) Tier() string { return "postgres" }

// The section has a limit of its own; the scopes past it are reported as failed.
func TestRestore_SqlMemSectionStopsAtItsLimit(t *testing.T) {
	old := restoreSqlMemLimit
	restoreSqlMemLimit = 50 * time.Millisecond
	defer func() { restoreSqlMemLimit = old }()
	var res RestoreResult
	sec := &SqlMemSection{Tier: "sqlite", Scopes: []SqlMemScope{{ScopeID: "a"}, {ScopeID: "b"}}}
	restoreSqlMem(context.Background(), &fakeSqlMem{slow: time.Minute}, sec, &res)
	if got := reasons(res); got != "a=failed b=failed" || !warningsContain(res.Warnings, "may spend on SQL Memory") {
		t.Errorf("not restored = %q, warnings %q", got, res.Warnings)
	}
}

func TestRestore_CountsSectionsItDoesNotKnow(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newTestStore(t)
	defer cleanup()
	raw, _ := json.Marshal(map[string]any{"schema_version": SchemaVersion, "sections": map[string]any{"from_the_future": map[string]string{"version": "1.0"}}})
	res, err := Restore(ctx, s, raw, RestoreOptions{})
	if err != nil || res.SectionsSkipped != 1 {
		t.Errorf("sections_skipped = %d (%v), want 1", res.SectionsSkipped, err)
	}
}
