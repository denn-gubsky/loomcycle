package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func sessionsIndexJob(name string) onlineJob {
	return onlineJob{name: name, index: name, table: "sessions",
		create: "CREATE INDEX CONCURRENTLY " + name + " ON sessions (created_at)"}
}

func testConn(t *testing.T, dsn string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func mustExec(t *testing.T, conn *pgx.Conn, sql string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func onlineJobsFixture(t *testing.T) string {
	t.Helper()
	fix := freshSchema(t, pgDSNFromEnv(t))
	t.Cleanup(fix.cleanup)
	s := fix.store.(*Store)
	return s.DirectPool().Config().ConnString()
}

func TestOnlineJobs_NamesAreUniqueAndEachHasOneKindOfWork(t *testing.T) {
	seen := map[string]bool{}
	for _, j := range onlineJobs {
		if j.name == "" || seen[j.name] {
			t.Errorf("job %q: the name is empty or used twice", j.name)
		}
		seen[j.name] = true
		if (j.create == "") == (j.run == nil) {
			t.Errorf("job %q: want either an index or a func", j.name)
		}
		if j.create != "" && (!strings.Contains(j.create, "INDEX CONCURRENTLY "+j.index+" ON "+j.table+" ")) {
			t.Errorf("job %q: %q does not build %s on %s concurrently", j.name, j.create, j.index, j.table)
		}
	}
}

// A killed build leaves an invalid index of the same name, which makes CREATE
// INDEX fail for ever unless it is dropped.
func TestOnlineJobs_AnUnfinishedIndexIsBuiltAgain(t *testing.T) {
	dsn, ctx := onlineJobsFixture(t), context.Background()
	jobs := []onlineJob{sessionsIndexJob("oj_sessions_a")}
	blocker, builder := testConn(t, dsn), testConn(t, dsn)

	// An open writer makes the concurrent build wait; cancelling it there is
	// what a killed process leaves.
	mustExec(t, blocker, `BEGIN; LOCK TABLE sessions IN ROW EXCLUSIVE MODE`)
	mustExec(t, builder, `SET lock_timeout = '300ms'`)
	if _, err := builder.Exec(ctx, jobs[0].create); err == nil {
		t.Fatal("the build did not wait for the open writer")
	}
	mustExec(t, blocker, `ROLLBACK`)
	var invalid bool
	if err := blocker.QueryRow(ctx, `SELECT NOT indisvalid FROM pg_index WHERE indexrelid = 'oj_sessions_a'::regclass`).Scan(&invalid); err != nil || !invalid {
		t.Fatalf("no invalid index is left: %v, %v", invalid, err)
	}
	if left, err := pendingNames(ctx, dsn, jobs); err != nil || len(left) != 1 {
		t.Fatalf("pending = %v, %v; an invalid index must count as not done", left, err)
	}
	if err := runOnlineJobs(ctx, dsn, jobs, false, time.Second); err != nil {
		t.Fatal(err)
	}
	if left, err := pendingNames(ctx, dsn, jobs); err != nil || len(left) != 0 {
		t.Fatalf("pending = %v, %v after the run", left, err)
	}
	// Dropped by hand, it is built again although the row says done.
	mustExec(t, blocker, `DROP INDEX oj_sessions_a`)
	if left, _ := pendingNames(ctx, dsn, jobs); len(left) != 1 {
		t.Fatalf("pending = %v, want the dropped index", left)
	}
}

func TestOnlineJobs_ASecondProcessWaitsForTheFirst(t *testing.T) {
	dsn, ctx := onlineJobsFixture(t), context.Background()
	started, release := make(chan struct{}), make(chan struct{})
	runs := 0
	jobs := []onlineJob{{name: "oj_once", run: func(context.Context, *pgx.Conn) error {
		runs++
		close(started)
		<-release
		return nil
	}}}
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- runOnlineJobs(ctx, dsn, jobs, false, 20*time.Millisecond) }()
	<-started
	go func() { second <- runOnlineJobs(ctx, dsn, jobs, false, 20*time.Millisecond) }()
	select {
	case err := <-second:
		t.Fatalf("the second returned while the first still works: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := errors.Join(<-first, <-second); err != nil {
		t.Fatal(err)
	}
	if runs != 1 {
		t.Errorf("the job ran %d times, want 1", runs)
	}
}

func TestOnlineJobs_AFailedJobIsRecordedAndDoesNotStopTheNext(t *testing.T) {
	dsn, ctx := onlineJobsFixture(t), context.Background()
	fails := true
	jobs := []onlineJob{
		{name: "oj_fails", run: func(context.Context, *pgx.Conn) error {
			if fails {
				return errors.New("no luck")
			}
			return nil
		}},
		sessionsIndexJob("oj_sessions_b"),
	}
	if err := runOnlineJobs(ctx, dsn, jobs, false, time.Millisecond); err == nil || !strings.Contains(err.Error(), "no luck") {
		t.Fatalf("err = %v", err)
	}
	if left, _ := pendingNames(ctx, dsn, jobs); len(left) != 1 || left[0] != "oj_fails" {
		t.Fatalf("pending = %v, want only the failed one", left)
	}
	var msg string
	if err := testConn(t, dsn).QueryRow(ctx, `SELECT error FROM online_jobs WHERE name = 'oj_fails' AND done_at IS NULL`).Scan(&msg); err != nil || msg != "no luck" {
		t.Fatalf("recorded error = %q, %v", msg, err)
	}
	fails = false
	if err := runOnlineJobs(ctx, dsn, jobs, false, time.Millisecond); err != nil {
		t.Fatal(err)
	}
}

// While a migration waits for a lock, everyone who wants the table waits
// behind it. So it must give way, leave the version clean, and go on later.
func TestMigrateUp_GivesWayWhileATableIsLockedAndThenApplies(t *testing.T) {
	dsn := onlineJobsFixture(t)
	conn, blocker := testConn(t, dsn), testConn(t, dsn)
	newest, err := highestEmbeddedVersion()
	if err != nil {
		t.Fatal(err)
	}
	// As if the migration that creates online_jobs were still to come, and
	// those after it (they are all IF NOT EXISTS or the test fails loudly).
	const version = 204
	mustExec(t, conn, `DROP TABLE online_jobs; UPDATE schema_migrations SET version = 203`)
	// CREATE TABLE IF NOT EXISTS waits for whoever creates the same name.
	mustExec(t, blocker, `BEGIN; CREATE TABLE online_jobs (name TEXT)`)

	m, err := newMigratorWaiting(dsn, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer closeMigrator(m)
	err = migrateUpRetrying(m, 300*time.Millisecond, 20*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "could not lock a table") {
		t.Fatalf("err = %v, want it to give up on the lock", err)
	}
	if v, dirty, err := MigrateStatus(dsn); err != nil || dirty || v != version-1 {
		t.Fatalf("version = %d dirty = %v, %v; want %d clean", v, dirty, err, version-1)
	}

	done := make(chan error, 1)
	go func() { done <- migrateUpRetrying(m, time.Minute, 20*time.Millisecond) }()
	time.Sleep(300 * time.Millisecond)
	mustExec(t, blocker, `ROLLBACK`)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if v, dirty, err := MigrateStatus(dsn); err != nil || dirty || v != newest {
		t.Fatalf("version = %d dirty = %v, %v; want %d clean", v, dirty, err, newest)
	}
}

// A page of MemoryListAfter is read from the index in order: in the collation
// of the primary key it would read and sort the whole scope every time.
func TestMemoryListAfter_ReadsItsPageFromTheByteOrderIndex(t *testing.T) {
	dsn, ctx := onlineJobsFixture(t), context.Background()
	if err := runOnlineJobs(ctx, dsn, memoryKeyOrderJobs, false, time.Second); err != nil {
		t.Fatal(err)
	}
	conn := testConn(t, dsn)
	mustExec(t, conn, `INSERT INTO memory (tenant_id, scope, scope_id, key, value, created_at, updated_at)
		SELECT 't', 'user', 'u', 'k' || i, '1', now(), now() FROM generate_series(1, 20000) i`)
	mustExec(t, conn, `ANALYZE memory`)
	rows, err := conn.Query(ctx, `EXPLAIN `+memoryListAfterSQL, "t", "user", "u", "k%", "k5", 200)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(lines, "\n")
	if !strings.Contains(plan, "memory_by_key_bytes") || strings.Contains(plan, "Sort") {
		t.Errorf("the page is not read in order from the index:\n%s", plan)
	}
}
