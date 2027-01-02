package main

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/denn-gubsky/loomcycle/internal/store/postgres"
)

func TestFleet_TenantsDifferInSizeAndCoverEveryUser(t *testing.T) {
	sizes := func(f fleet) []int {
		out := make([]int, f.tenants)
		for n := range f.users {
			out[f.tenantOf(n)]++
		}
		return out
	}
	got := sizes(fleet{users: 10000, tenants: 20})
	if got[0] != 5000 || got[19] != 50 {
		t.Errorf("largest and smallest tenant = %d and %d users, want 5000 and 50", got[0], got[19])
	}
	if mid := got[1:19]; slices.Min(mid) < 274 || slices.Max(mid) > 276 {
		t.Errorf("the other tenants = %v, want about 275 users each", mid)
	}
	for _, f := range []fleet{{2, 1}, {4, 2}, {6, 3}, {41, 20}, {1000, 20}} {
		if got := sizes(f); slices.Min(got) < 1 {
			t.Errorf("%+v has a tenant with no user: %v", f, got)
		}
	}
	if (fleet{users: 5, tenants: 3}).check() == nil {
		t.Error("5 users in 3 tenants are accepted")
	}
}

// The seeder writes the store's tables behind its back, so this holds it to
// the schema as it is now: every row goes in, and the tables come out with the
// indexes, keys and triggers they had.
func TestSeed_FillsTheStoreAndLeavesItsSchemaAsItWas(t *testing.T) {
	dsn := newDatabase(t)
	if err := postgres.MigrateUp(dsn); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.WithoutCancel(ctx))
	before := schemaOf(t, c)

	o := seedOptions{fleet: fleet{users: 100, tenants: 5}, dsn: dsn, chats: 250, runsPer: 3, eventsPer: 10, days: 30, workers: 3, batchChats: 40}
	if err := seed(ctx, o, io.Discard); err != nil {
		t.Fatal(err)
	}
	if after := schemaOf(t, c); before != after {
		t.Errorf("the schema changed.\nbefore:\n%s\nafter:\n%s", before, after)
	}
	for sql, want := range map[string]int64{
		`SELECT count(*) FROM sessions`:                          250,
		`SELECT count(*) FROM runs WHERE status = 'completed'`:   750,
		`SELECT count(*) FROM events`:                            7500,
		`SELECT count(*) FROM token_usage`:                       750,
		`SELECT count(DISTINCT user_id) FROM sessions`:           100,
		`SELECT count(DISTINCT tenant_id) FROM runs`:             5,
		`SELECT count(*) FROM runs WHERE completed_at > now()`:   0,
		`SELECT nextval(pg_get_serial_sequence('events','seq'))`: 7501,
		`SELECT count(*) FROM runs r JOIN sessions s ON s.id = r.session_id WHERE (r.user_id, r.tenant_id) IS DISTINCT FROM (s.user_id, s.tenant_id)`: 0,
		// What the runs' trigger would have kept.
		`SELECT count(*) FROM sessions s WHERE last_activity_at IS DISTINCT FROM (SELECT max(completed_at) FROM runs WHERE session_id = s.id)`: 0,
		// A run's text events hold its final answer.
		`SELECT count(*) FROM runs r WHERE result->>'final_text' IS DISTINCT FROM (SELECT string_agg(convert_from(payload, 'UTF8')::json->>'text', '' ORDER BY seq) FROM events WHERE run_id = r.id AND type = 'text')`: 0,
	} {
		var got int64
		if err := c.QueryRow(ctx, sql).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %d (%v), want %d", sql, got, err, want)
		}
	}
	// The harness's own check of an answer takes a seeded one.
	var text string
	if err := c.QueryRow(ctx, `SELECT result->>'final_text' FROM runs LIMIT 1`).Scan(&text); err != nil {
		t.Fatal(err)
	}
	a := answer{sent: time.Now()}
	a.feed(text, time.Now(), func(time.Duration) {})
	if wrong := a.finish(2 * (o.eventsPer - fixedEvents)); len(wrong) != 0 {
		t.Errorf("a seeded answer: %v", wrong)
	}

	if err := seed(ctx, o, io.Discard); err == nil || !strings.Contains(err.Error(), "already has chats") {
		t.Errorf("a second seed: %v, want it refused", err)
	}
	if after := schemaOf(t, c); before != after {
		t.Error("a refused seed changed the schema")
	}
}

// newDatabase makes a database on the server of LOOMCYCLE_TEST_PG_DSN, which
// goes with the test.
func newDatabase(t *testing.T) string {
	t.Helper()
	server := os.Getenv("LOOMCYCLE_TEST_PG_DSN")
	if server == "" {
		t.Skip("LOOMCYCLE_TEST_PG_DSN is not set")
	}
	u, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("scale_seed_%d", time.Now().UnixNano())
	exec := func(sql string) {
		c, err := pgx.Connect(context.Background(), server)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close(context.Background())
		if _, err := c.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE DATABASE " + name)
	t.Cleanup(func() { exec("DROP DATABASE " + name + " WITH (FORCE)") })
	u.Path = "/" + name
	return u.String()
}

// schemaOf lists the seeded tables' indexes, constraints and triggers.
func schemaOf(t *testing.T, c *pgx.Conn) string {
	t.Helper()
	var out string
	if err := c.QueryRow(t.Context(), `SELECT string_agg(x, E'\n' ORDER BY x) FROM (
			SELECT indexdef AS x FROM pg_indexes WHERE tablename = ANY($1)
			UNION ALL SELECT conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid) || ' ' || convalidated FROM pg_constraint WHERE conrelid::regclass::text = ANY($1)
			UNION ALL SELECT tgrelid::regclass || ' ' || tgname || ' ' || tgenabled::text FROM pg_trigger WHERE NOT tgisinternal AND tgrelid::regclass::text = ANY($1)) s`,
		seededTables).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}
