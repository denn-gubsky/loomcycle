package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
)

// The seeder fills the store's big tables with what months of use leave
// behind: finished chats, their runs, events and usage. The rows come from SQL
// inside Postgres, since 50M of them through the API would take days. They have
// the shape the runtime writes for the mock's streaming model, so a seeded chat
// reads, and can be continued, like any other.
//
// It works on the schema of any build from v1.197.0 on: it names the columns it
// fills, and leaves the newer ones to their defaults.

type seedOptions struct {
	fleet
	dsn        string
	chats      int
	runsPer    int
	eventsPer  int
	days       int
	workers    int
	batchChats int
}

// fixedEvents is how many of a run's events are not text: four before the
// answer, two after it.
const fixedEvents = 6

// seededTables are the tables filled, parents first.
var seededTables = []string{"sessions", "runs", "events", "token_usage"}

func runSeed(ctx context.Context, args []string) error {
	o := seedOptions{batchChats: 2000}
	fs := flag.NewFlagSet("seed", flag.ExitOnError)
	fs.StringVar(&o.dsn, "pg-dsn", os.Getenv("LOOMCYCLE_PG_DSN"), "the store's Postgres, migrated and with no chats (default $LOOMCYCLE_PG_DSN)")
	fs.IntVar(&o.users, "users", 10000, "users, load-user-0 and up")
	fs.IntVar(&o.tenants, "tenants", 20, "tenants, load-t00 and up; the first has half the users, the last 0.5%")
	fs.IntVar(&o.chats, "chats", 200000, "chats, shared out evenly over the users")
	fs.IntVar(&o.runsPer, "runs-per-chat", 5, "finished runs in each chat")
	fs.IntVar(&o.eventsPer, "events-per-run", 50, "events of each run")
	fs.IntVar(&o.days, "days", 180, "how far back the chats go")
	fs.IntVar(&o.workers, "workers", 4, "connections inserting, and building indexes, at once")
	_ = fs.Parse(args)
	if o.dsn == "" {
		return errors.New("seed: needs --pg-dsn")
	}
	if err := o.check(); err != nil {
		return fmt.Errorf("seed: %w", err)
	}
	if o.chats < 1 || o.runsPer < 1 || o.runsPer > 60 || o.eventsPer <= fixedEvents || o.days < 1 || o.workers < 1 {
		return fmt.Errorf("seed: needs --chats, --days and --workers >= 1, --runs-per-chat from 1 to 60, and --events-per-run over %d", fixedEvents)
	}
	return seed(ctx, o, os.Stdout)
}

func seed(ctx context.Context, o seedOptions, out io.Writer) error {
	cfg, err := pgxpool.ParseConfig(o.dsn)
	if err != nil {
		return err
	}
	cfg.MaxConns = int32(o.workers)
	// For these sessions only. A crash loses the seed's last moments, and the
	// seed is then thrown away.
	cfg.ConnConfig.RuntimeParams["synchronous_commit"] = "off"
	cfg.ConnConfig.RuntimeParams["maintenance_work_mem"] = "1GB"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()

	// Everything below drops the tables' indexes and keys for a while. That is
	// for a database made for this test, never for one in use.
	var used bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sessions) OR EXISTS (SELECT 1 FROM token_usage) OR EXISTS (SELECT 1 FROM pg_class WHERE relname = 'load_seed_users' AND relnamespace = current_schema()::regnamespace)`).Scan(&used); err != nil {
		return fmt.Errorf("seed: is the database migrated? %w", err)
	}
	if used {
		return errors.New("seed: the database already has chats, usage or an unfinished seed: seed only a new one")
	}
	var activity bool // the column RFC JM's phase 5 adds
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'sessions' AND column_name = 'last_activity_at')`).Scan(&activity); err != nil {
		return err
	}

	step := func(name string, fn func() error) error {
		began := time.Now()
		if err := fn(); err != nil {
			return fmt.Errorf("seed: %s: %w (start again with a new database)", name, err)
		}
		fmt.Fprintf(out, "%-32s %8.1f s\n", name, time.Since(began).Seconds())
		return nil
	}
	if err := step("users", func() error { return seedUsers(ctx, pool, o.fleet) }); err != nil {
		return err
	}
	var rebuild schemaParts
	if err := step("drop indexes and keys", func() (err error) { rebuild, err = dropParts(ctx, pool); return err }); err != nil {
		return err
	}
	if err := step("rows", func() error { return seedRows(ctx, pool, o, activity) }); err != nil {
		return err
	}
	if err := step("build indexes", func() error { return inParallel(ctx, pool, rebuild.indexes) }); err != nil {
		return err
	}
	if err := step("check keys", func() error { return inParallel(ctx, pool, rebuild.foreignKeys) }); err != nil {
		return err
	}
	return step("vacuum and analyze", func() error {
		var stmts []string
		for _, t := range seededTables {
			stmts = append(stmts, "ALTER TABLE "+t+" ENABLE TRIGGER USER", "VACUUM ANALYZE "+t)
		}
		for _, s := range append(stmts, "DROP TABLE load_seed_users") {
			if _, err := pool.Exec(ctx, s); err != nil {
				return fmt.Errorf("%s: %w", s, err)
			}
		}
		return printSizes(ctx, pool, out)
	})
}

// seedUsers writes the users to a table of their own, which the other
// statements join; it goes when the seed is done.
func seedUsers(ctx context.Context, pool *pgxpool.Pool, f fleet) error {
	if _, err := pool.Exec(ctx, `CREATE UNLOGGED TABLE load_seed_users (n INT PRIMARY KEY, user_id TEXT NOT NULL, tenant_id TEXT NOT NULL)`); err != nil {
		return err
	}
	_, err := pool.CopyFrom(ctx, pgx.Identifier{"load_seed_users"}, []string{"n", "user_id", "tenant_id"},
		pgx.CopyFromSlice(f.users, func(n int) ([]any, error) {
			return []any{n, userName(n), tenantName(f.tenantOf(n))}, nil
		}))
	return err
}

// schemaParts are the statements that put back what dropParts removed.
type schemaParts struct{ indexes, foreignKeys []string }

// dropParts removes the seeded tables' plain indexes and the foreign keys on
// them, and stops their triggers: rows go in several times faster without. The
// primary keys stay, as other tables' keys rest on them.
func dropParts(ctx context.Context, pool *pgxpool.Pool) (schemaParts, error) {
	var p schemaParts
	tx, err := pool.Begin(ctx)
	if err != nil {
		return p, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var drop []string
	read := func(into *[]string, sql string) error {
		rows, err := tx.Query(ctx, sql, seededTables)
		if err != nil {
			return err
		}
		var add, del string
		_, err = pgx.ForEachRow(rows, []any{&add, &del}, func() error {
			*into, drop = append(*into, add), append(drop, del)
			return nil
		})
		return err
	}
	if err := read(&p.foreignKeys, `SELECT format('ALTER TABLE %s ADD CONSTRAINT %I %s', conrelid::regclass, conname, pg_get_constraintdef(oid)),
			format('ALTER TABLE %s DROP CONSTRAINT %I', conrelid::regclass, conname)
		FROM pg_constraint WHERE contype = 'f' AND connamespace = current_schema()::regnamespace AND conrelid::regclass::text = ANY($1)`); err != nil {
		return p, err
	}
	if err := read(&p.indexes, `SELECT pg_get_indexdef(i.indexrelid), format('DROP INDEX %s', i.indexrelid::regclass)
		FROM pg_index i JOIN pg_class t ON t.oid = i.indrelid
		WHERE t.relnamespace = current_schema()::regnamespace AND t.relname = ANY($1)
		  AND NOT EXISTS (SELECT 1 FROM pg_constraint c WHERE c.conindid = i.indexrelid)`); err != nil {
		return p, err
	}
	for _, t := range seededTables {
		drop = append(drop, "ALTER TABLE "+t+" DISABLE TRIGGER USER")
	}
	for _, s := range drop {
		if _, err := tx.Exec(ctx, s); err != nil {
			return p, fmt.Errorf("%s: %w", s, err)
		}
	}
	return p, tx.Commit(ctx)
}

func inParallel(ctx context.Context, pool *pgxpool.Pool, stmts []string) error {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(int(pool.Config().MaxConns))
	for _, s := range stmts {
		g.Go(func() error {
			if _, err := pool.Exec(ctx, s); err != nil {
				return fmt.Errorf("%s: %w", s, err)
			}
			return nil
		})
	}
	return g.Wait()
}

// seedSQL fills one table for the chats from $1 to $2, both included. $3 is
// when the first chat began and $4 the seconds from one chat to the next; the
// chats go round the users, so each user has old and new ones. $5 is the runs of
// a chat and $6 the events of a run. A chat's runs are a minute apart.
//
// seq follows the run's number, so it grows with time, as it does in a live
// store.
const (
	seedRun = `FROM (SELECT c, r, c * $5::bigint + r AS run, $3::timestamptz + c * $4::float8 * interval '1 second' + r * interval '1 minute' AS began
			FROM generate_series($1::bigint, $2::bigint) c, generate_series(0, $5::bigint - 1) r) x
		JOIN load_seed_users u ON u.n = x.c % (SELECT count(*) FROM load_seed_users)`
	seedChatID = `'s_' || md5('load-chat-' || c)`
	seedRunID  = `'r_' || md5('load-run-' || run)`
	// Two deltas a row: what the runtime joins at the mock's 20 a second.
	seedText = `format('%s:%s;%s:%s;', 2*i, 100000*i, 2*i + 1, 100000*i + 50000)`

	seedSessions = `INSERT INTO sessions (id, tenant_id, agent, user_id, created_at%s)
		SELECT ` + seedChatID + `, u.tenant_id, 'load-chat', u.user_id, began%s
		FROM (SELECT c, $3::timestamptz + c * $4::float8 * interval '1 second' AS began FROM generate_series($1::bigint, $2::bigint) c) x
		JOIN load_seed_users u ON u.n = x.c %% (SELECT count(*) FROM load_seed_users)`
	seedRuns = `INSERT INTO runs (id, session_id, status, started_at, completed_at, stop_reason, input_tokens, output_tokens,
			model, agent_id, user_id, last_heartbeat_at, provider, tenant_id, credential_source, run_config, result)
		SELECT ` + seedRunID + `, ` + seedChatID + `, 'completed', began, began + interval '30 seconds', 'end_turn', 5, 2 * ($6::bigint - 6),
			'mock-chat', 'a_' || left(md5('load-agent-' || run), 16), u.user_id, began + interval '30 seconds', 'mock', u.tenant_id, 'operator',
			'{"agent_version": {"static": true}, "iteration_limit": 16}', jsonb_build_object('final_text', a.answer)
		` + seedRun + `,
		(SELECT string_agg(` + seedText + `, '' ORDER BY i) AS answer FROM generate_series(0, $6::bigint - 7) i) a`
	seedEvents = `INSERT INTO events (seq, session_id, run_id, ts, type, payload)
		SELECT run * $6::bigint + k + 1, ` + seedChatID + `, ` + seedRunID + `, began + k * interval '100 milliseconds', e.type, convert_to(e.payload, 'UTF8')
		` + seedRun + `,
		(SELECT k, CASE k WHEN 0 THEN 'user_input' WHEN 1 THEN 'system_prompt' WHEN 2 THEN 'started' WHEN 3 THEN 'prompt_snapshot'
				WHEN $6::bigint - 2 THEN 'usage' WHEN $6::bigint - 1 THEN 'done' ELSE 'text' END AS type,
			CASE k WHEN 0 THEN '[{"role":"user","content":[{"type":"trusted-text","text":"go on"}]}]'
				WHEN 1 THEN '{"system_prompt":"Streams an answer."}'
				WHEN 2 THEN '{"type":"started"}'
				WHEN 3 THEN '{"type":"prompt_snapshot","prompt_snapshot":{"system":[{"type":"text","text":"Streams an answer."}],"input":[{"type":"text","text":"go on"}]}}'
				WHEN $6::bigint - 2 THEN format('{"type":"usage","usage":{"input_tokens":5,"output_tokens":%s,"model":"mock-chat","provider":"mock","timing":{"duration_ms":5006,"ttft_ms":56}}}', 2 * ($6::bigint - 6))
				WHEN $6::bigint - 1 THEN format('{"type":"done","usage":{"input_tokens":5,"output_tokens":%s,"model":"mock-chat","provider":"mock"},"stop_reason":"end_turn"}', 2 * ($6::bigint - 6))
				ELSE '{"type":"text","text":"' || (SELECT ` + seedText + ` FROM (SELECT k - 4 AS i) n) || '"}' END AS payload
			FROM generate_series(0, $6::bigint - 1) k) e
		ORDER BY 1`
	seedUsage = `INSERT INTO token_usage (run_id, session_id, tenant_id, user_id, agent_id, provider, model, credential_source, input_tokens, output_tokens, ts, duration_ms, ttft_ms, tier)
		SELECT ` + seedRunID + `, ` + seedChatID + `, u.tenant_id, u.user_id, 'a_' || left(md5('load-agent-' || run), 16), 'mock', 'mock-chat', 'operator',
			5, 2 * ($6::bigint - 6), began + interval '30 seconds', 5006, 56, 'pinned'
		` + seedRun
)

func seedRows(ctx context.Context, pool *pgxpool.Pool, o seedOptions, activity bool) error {
	sessions, sessionArgs := fmt.Sprintf(seedSessions, "", ""), 4
	if activity {
		sessions = fmt.Sprintf(seedSessions, ", last_activity_at", ", began + ($5::bigint - 1) * interval '1 minute' + interval '30 seconds'")
		sessionArgs = 5
	}
	// The newest chat ends two hours ago, so no row is from the future.
	span := time.Duration(o.days) * 24 * time.Hour
	began := time.Now().Add(-span - 2*time.Hour - time.Duration(o.runsPer)*time.Minute)
	gap := span.Seconds() / float64(o.chats)

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(o.workers)
	for from := 0; from < o.chats; from += o.batchChats {
		to := min(from+o.batchChats, o.chats) - 1
		g.Go(func() error {
			for _, s := range []struct {
				sql  string
				args int // how many of the arguments it uses
			}{{sessions, sessionArgs}, {seedRuns, 6}, {seedEvents, 6}, {seedUsage, 6}} {
				args := []any{from, to, began, gap, o.runsPer, o.eventsPer}
				if _, err := pool.Exec(gctx, s.sql, args[:s.args]...); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	_, err := pool.Exec(ctx, `SELECT setval(pg_get_serial_sequence('events', 'seq'), $1)`, int64(o.chats)*int64(o.runsPer)*int64(o.eventsPer))
	return err
}

func printSizes(ctx context.Context, pool *pgxpool.Pool, out io.Writer) error {
	rows, err := pool.Query(ctx, `SELECT relname, reltuples::bigint, pg_total_relation_size(oid) FROM pg_class WHERE relnamespace = current_schema()::regnamespace AND relname = ANY($1) ORDER BY 3 DESC`, seededTables)
	if err != nil {
		return err
	}
	var name string
	var n, size int64
	_, err = pgx.ForEachRow(rows, []any{&name, &n, &size}, func() error {
		fmt.Fprintf(out, "  %-14s %12d rows %9.2f GiB\n", name, n, float64(size)/(1<<30))
		return nil
	})
	return err
}

// seedDocuments writes one document for each of n users, over the API: in
// Postgres a user's documents are a schema and a role of their own, which only
// the runtime makes. The bearer must be an admin's, to write for others.
func seedDocuments(ctx context.Context, c *client, bases []string, f fleet, n int) error {
	g, ctx := errgroup.WithContext(ctx)
	// Few at once: a new user's schema and role are made over the few admin
	// connections a replica keeps to SQL Memory.
	g.SetLimit(2)
	for i := range n {
		user := i * f.users / n // spread over the tenants
		g.Go(func() error {
			body, err := json.Marshal(map[string]string{"op": "import_md", "scope": "user", "markdown": "# Seeded\n\n" + strings.Repeat("Written by the load test's seeder. ", 20)})
			if err != nil {
				return err
			}
			q := url.Values{"tenant": {tenantName(f.tenantOf(user))}, "scope_id": {userName(user)}}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, bases[i%len(bases)]+"/v1/_document?"+q.Encode(), bytes.NewReader(body))
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+c.token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := c.http.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("document of %s: %d %s", userName(user), resp.StatusCode, strings.TrimSpace(string(msg)))
			}
			return nil
		})
	}
	return g.Wait()
}
