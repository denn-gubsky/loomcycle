//go:build unix

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// mixedVersionYAML adds to the sleeper an agent that answers at once and one
// that writes to memory and a channel.
const mixedVersionYAML = clusterPauseYAML + `
  quick:
    provider: mock
    model: mock-generic
    system_prompt: hi
  writer:
    provider: code-js
    tools: [Memory, Channel]
    memory_scopes: [user]
    channels: { publish: [mixed] }
    code: |
      function run(input) {
        Channel.publish({channel: "mixed", value: {n: 1}});
        return JSON.stringify(Memory.incr({scope: "user", key: "count"}));
      }
channels:
  mixed: { scope: global, semantic: queue }
`

// mixedVersionToken is the operator both releases know: history over the whole
// tenant needs one.
const mixedVersionToken = "mixed-version-test"

// The last release and this build serve one database side by side, as in an
// upgrade that replaces one replica at a time. Each must read and write what
// the other writes, after this build's migrations ran.
//
// LOOMCYCLE_TEST_PREVIOUS_BIN is the last release's binary
// (scripts/ci/previous-release.sh builds it); LOOMCYCLE_TEST_PG_DSN as in
// shutdown_pause_cluster_boot_test.go.
func TestBoot_MixedVersionsServeOneDatabase(t *testing.T) {
	dsn, previous := os.Getenv("LOOMCYCLE_TEST_PG_DSN"), os.Getenv("LOOMCYCLE_TEST_PREVIOUS_BIN")
	if dsn == "" || previous == "" {
		t.Skip("LOOMCYCLE_TEST_PG_DSN or LOOMCYCLE_TEST_PREVIOUS_BIN not set")
	}
	b := newShutdownPauseBoot(t)
	if err := os.WriteFile(b.cfgPath, []byte(mixedVersionYAML+localWorkspaceYAML(b.volume)), 0o600); err != nil {
		t.Fatal(err)
	}
	clusterDSN := freshClusterDatabase(t, dsn)
	boot := func(bin, replica string) *runningBoot {
		t.Helper()
		with := *b
		with.bin = bin
		rb := with.startOn(t, freePort(t), "LOOMCYCLE_PG_DSN="+clusterDSN, "LOOMCYCLE_REPLICA_ID="+replica,
			"LOOMCYCLE_AUTH_TOKEN="+mixedVersionToken)
		rb.token = mixedVersionToken
		waitReady(t, rb)
		return rb
	}
	// Migrated by hand, as the guide says: with automatic migration a replica of
	// the last release refuses to start on a schema it does not know.
	migrate := func(bin string) {
		t.Helper()
		cmd := exec.Command(bin, "migrate", "up")
		cmd.Dir, cmd.Env = b.dir, []string{"HOME=" + filepath.Join(b.dir, "home"), "PATH=/usr/bin:/bin", "LOOMCYCLE_PG_DSN=" + clusterDSN}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s migrate up: %v\n%s", bin, err, out)
		}
	}
	pool := clusterPool(t, clusterDSN)

	migrate(previous)
	last := boot(previous, "mixed-last")
	oldChat := chatOn(t, last, "", "quick")
	before := readSchema(t, pool)
	migrate(b.bin)
	next := boot(b.bin, "mixed-next")
	after := readSchema(t, pool)
	for _, problem := range before.brokenBy(after) {
		t.Errorf("the last release cannot write to this schema: %s", problem)
	}

	// A replica of the last release that restarts meanwhile comes back.
	stop(t, last)
	last = boot(previous, "mixed-last")

	// Chats: each continues one the other started, and both list them all.
	newChat := chatOn(t, next, "", "quick")
	for _, rb := range []*runningBoot{last, next} {
		chatOn(t, rb, oldChat, "quick")
		chatOn(t, rb, newChat, "quick")
	}
	for name, rb := range map[string]*runningBoot{"last": last, "next": next} {
		list := string(call(t, rb, "/v1/_history", `{"op":"list","scope":"tenant","limit":10}`))
		if !strings.Contains(list, oldChat) || !strings.Contains(list, newChat) {
			t.Errorf("the %s release does not list both chats: %s", name, list)
		}
		chat := string(call(t, rb, "/v1/_history", fmt.Sprintf(`{"op":"get","scope":"tenant","session_id":%q}`, oldChat)))
		// Three messages and their three answers.
		if !strings.Contains(chat, `"turns_total":6}`) || strings.Count(chat, `"type":"text","text":"ok"`) != 3 {
			t.Errorf("the %s release does not read 6 turns in the chat both continued: %s", name, chat)
		}
	}

	// Memory and a channel, written in turn.
	for range 3 {
		chatOn(t, last, "", "writer")
		chatOn(t, next, "", "writer")
	}
	var count int
	if err := pool.QueryRow(context.Background(), `SELECT value::text::int FROM memory WHERE key = 'count'`).Scan(&count); err != nil || count != 6 {
		t.Errorf("the counter both added to = %d %v, want 6", count, err)
	}
	read := 0
	for _, rb := range []*runningBoot{last, next, last, next} {
		var page struct {
			Messages   []json.RawMessage `json:"messages"`
			NextCursor string            `json:"next_cursor"`
		}
		if err := json.Unmarshal(call(t, rb, "/v1/_channels/mixed/subscribe", `{"max_messages":2}`), &page); err != nil {
			t.Fatal(err)
		}
		read += len(page.Messages)
		if len(page.Messages) > 0 {
			call(t, rb, "/v1/_channels/mixed/ack", fmt.Sprintf(`{"cursor":%q}`, page.NextCursor))
		}
	}
	if read != 6 {
		t.Errorf("the releases read %d messages in turn, want each of the 6 once", read)
	}

	// Coordination: a pause, a resume and a cancel asked of one reach a run on
	// the other.
	for i, pair := range [][2]*runningBoot{{last, next}, {next, last}} {
		holder, other, agentID := pair[0], pair[1], fmt.Sprintf("mixed-%d", i)
		holder.startRun(t, agentID)
		call(t, other, "/v1/_pause", "{}")
		waitRunState(t, pool, agentID, "paused", holder)
		call(t, other, "/v1/_resume", "{}")
		waitRunState(t, pool, agentID, "running", holder)
		call(t, other, "/v1/agents/"+agentID+"/cancel", "{}")
		waitRunState(t, pool, agentID, "cancelled", holder)
	}

	// What neither noticed: a statement Postgres refused is in the log only.
	refused := regexp.MustCompile(`SQLSTATE (42|23|22)[0-9A-Z]{3}`)
	for name, rb := range map[string]*runningBoot{"last": last, "next": next} {
		for line := range strings.SplitSeq(rb.out.String(), "\n") {
			if refused.MatchString(line) {
				t.Errorf("Postgres refused a statement of the %s release: %s", name, line)
			}
		}
	}
}

func stop(t *testing.T, rb *runningBoot) {
	t.Helper()
	if err := rb.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if exited, _ := rb.wait(20 * time.Second); !exited {
		t.Fatalf("the replica did not stop within 20s\n%s", rb.out.String())
	}
}

// chatOn runs agent in the chat, or in a new one for "", waits for its end and
// returns the chat.
func chatOn(t *testing.T, rb *runningBoot, chat, agent string) string {
	t.Helper()
	path, body := "/v1/runs", fmt.Sprintf(`{"agent":%q,"user_id":"u","prompt":"go"}`, agent)
	if chat != "" {
		path, body = "/v1/sessions/"+chat+"/messages", `{"segments":[{"role":"user","content":[{"type":"trusted-text","text":"again"}]}]}`
	}
	stream := string(call(t, rb, path, body))
	m := regexp.MustCompile(`"session_id":"([^"]+)"`).FindStringSubmatch(stream)
	if m == nil || !strings.Contains(stream, `"type":"done"`) || strings.Contains(stream, `"type":"error"`) {
		t.Fatalf("POST %s did not complete: %s\n%s", path, stream, rb.out.String())
	}
	return m[1]
}

func call(t *testing.T, rb *runningBoot, path, body string) []byte {
	t.Helper()
	client := &http.Client{Timeout: 60 * time.Second}
	req, err := http.NewRequest(http.MethodPost, rb.base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+rb.token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode/100 != 2 {
		t.Fatalf("POST %s = %d %v %s\n%s", path, resp.StatusCode, err, out, rb.out.String())
	}
	return out
}

func waitRunState(t *testing.T, pool *pgxpool.Pool, agentID, want string, holder *runningBoot) {
	t.Helper()
	var state string
	for deadline := time.Now().Add(40 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if err := pool.QueryRow(context.Background(),
			`SELECT CASE WHEN status = 'running' AND COALESCE(pause_state, '') NOT IN ('', 'running') THEN pause_state ELSE status END
			 FROM runs WHERE agent_id = $1 ORDER BY started_at DESC LIMIT 1`, agentID).Scan(&state); err != nil {
			t.Fatalf("read run: %v", err)
		}
		if state == want {
			return
		}
	}
	t.Fatalf("run %s is %q, want %q\n--- its replica ---\n%s", agentID, state, want, holder.out.String())
}

// dbSchema is what a statement of an older binary depends on.
type dbSchema struct {
	columns map[string]dbColumn // by table.column
	keys    map[string]bool     // table (columns) of each unique index
	tables  map[string]bool
}

type dbColumn struct {
	Table, Name, Type string
	Required          bool // NOT NULL and no default
}

func readSchema(t *testing.T, pool *pgxpool.Pool) dbSchema {
	t.Helper()
	ctx := context.Background()
	s := dbSchema{columns: map[string]dbColumn{}, keys: map[string]bool{}, tables: map[string]bool{}}
	rows, err := pool.Query(ctx, `
		SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod),
			a.attnotnull AND NOT a.atthasdef AND a.attidentity = ''
		FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped`)
	if err != nil {
		t.Fatal(err)
	}
	cols, err := pgx.CollectRows(rows, pgx.RowToStructByPos[dbColumn])
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cols {
		s.columns[c.Table+"."+c.Name] = c
		s.tables[c.Table] = true
	}
	// Without the name, the access method and the storage options: ON CONFLICT
	// finds an index by what it covers.
	rows, err = pool.Query(ctx, `
		SELECT i.indrelid::regclass::text || ' (' || (
				SELECT string_agg(pg_get_indexdef(i.indexrelid, k, true), ', ' ORDER BY pg_get_indexdef(i.indexrelid, k, true))
				FROM generate_series(1, i.indnkeyatts) k) || ')' || COALESCE(' WHERE ' || pg_get_expr(i.indpred, i.indrelid), '')
		FROM pg_index i JOIN pg_class c ON c.oid = i.indrelid
		WHERE i.indisunique AND i.indisvalid AND c.relnamespace = 'public'::regnamespace`)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		s.keys[k] = true
	}
	return s
}

// brokenBy lists what after took away from a binary that was written for s: a
// column, its type, a unique key an ON CONFLICT names, or the freedom to leave
// out a column it does not know.
func (s dbSchema) brokenBy(after dbSchema) []string {
	var out []string
	for name, c := range s.columns {
		now, ok := after.columns[name]
		switch {
		case !ok:
			out = append(out, "column "+name+" is gone")
		case now.Type != c.Type:
			out = append(out, fmt.Sprintf("column %s was %s and is %s", name, c.Type, now.Type))
		case now.Required && !c.Required:
			out = append(out, "column "+name+" now needs a value")
		}
	}
	for name, c := range after.columns {
		if _, known := s.columns[name]; !known && s.tables[c.Table] && c.Required {
			out = append(out, "new column "+name+" needs a value")
		}
	}
	for key := range s.keys {
		if !after.keys[key] {
			out = append(out, "unique key "+key+" is gone")
		}
	}
	slices.Sort(out)
	return out
}

func TestDBSchema_BrokenByNamesWhatAnOlderBinaryLoses(t *testing.T) {
	col := func(table, name, typ string, required bool) dbColumn { return dbColumn{table, name, typ, required} }
	schema := func(keys []string, cols ...dbColumn) dbSchema {
		s := dbSchema{columns: map[string]dbColumn{}, keys: map[string]bool{}, tables: map[string]bool{}}
		for _, c := range cols {
			s.columns[c.Table+"."+c.Name], s.tables[c.Table] = c, true
		}
		for _, k := range keys {
			s.keys[k] = true
		}
		return s
	}
	before := schema([]string{"a (id)", "a (x)"}, col("a", "id", "text", true), col("a", "x", "integer", false), col("a", "y", "text", false), col("a", "z", "text", false))
	after := schema([]string{"a (id)", "a (x, y)"}, col("a", "id", "text", true), col("a", "x", "bigint", false), col("a", "y", "text", true),
		col("a", "free", "text", false), col("a", "must", "text", true), col("b", "id", "text", true))
	want := []string{"column a.x was integer and is bigint", "column a.y now needs a value", "column a.z is gone",
		"new column a.must needs a value", "unique key a (x) is gone"}
	if got := before.brokenBy(after); !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if got := before.brokenBy(before); len(got) != 0 {
		t.Errorf("an unchanged schema breaks %q", got)
	}
}
