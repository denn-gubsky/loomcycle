package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	iofs "io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// v0.8.17 PR 4: CLI subcommands for the snapshot HTTP surface.
//
//   loomcycle snapshot [--description ...] [--include-history --since RFC3339]
//   loomcycle snapshots list [--limit N] [--label-contains S]
//   loomcycle snapshots export [--out file.json] <snapshot_id>
//   loomcycle snapshots delete <snapshot_id>
//   loomcycle restore <file.json>
//
// All commands share the --target / --token flags + env-var defaults
// from pause.go.

type snapshotCreateBody struct {
	Label               string `json:"label,omitempty"`
	IncludeHistory      bool   `json:"include_history,omitempty"`
	IncludeHistorySince string `json:"include_history_since,omitempty"`
	MaxBytes            int64  `json:"max_bytes,omitempty"`
}

type snapshotCreateResp struct {
	ID            string `json:"id"`
	CreatedAt     string `json:"created_at"`
	Label         string `json:"label,omitempty"`
	SchemaVersion int    `json:"schema_version"`
	ByteSize      int64  `json:"byte_size"`
	// Warnings names literal-looking credentials the capture carried, by
	// location; printed to stderr like a restore's warnings.
	Warnings []string `json:"warnings,omitempty"`
}

type snapshotListEntry struct {
	ID            string `json:"id"`
	CreatedAt     string `json:"created_at"`
	Label         string `json:"label,omitempty"`
	SchemaVersion int    `json:"schema_version"`
	ByteSize      int64  `json:"byte_size"`
}

type snapshotListResp struct {
	Entries []snapshotListEntry `json:"entries"`
}

type snapshotRestoreBody struct {
	IncludeHistory bool            `json:"include_history,omitempty"`
	JSON           json.RawMessage `json:"json,omitempty"`
}

type snapshotRestoreResp struct {
	AgentDefsRestored          int      `json:"agent_defs_restored,omitempty"`
	AgentDefActiveRestored     int      `json:"agent_def_active_restored,omitempty"`
	MemoryRestored             int      `json:"memory_restored,omitempty"`
	ChannelMessagesRestored    int      `json:"channel_messages_restored,omitempty"`
	ChannelCursorsRestored     int      `json:"channel_cursors_restored,omitempty"`
	EvaluationsRestored        int      `json:"evaluations_restored,omitempty"`
	PausedRunsRestored         int      `json:"paused_runs_restored,omitempty"`
	SynthesizedSessions        int      `json:"synthesized_sessions,omitempty"`
	TranscriptEventsRestored   int      `json:"transcript_events_restored,omitempty"`
	InteractionHistoryRestored int      `json:"interaction_history_restored,omitempty"`
	Warnings                   []string `json:"warnings,omitempty"`

	// Restored is every counter by name; absent from a server that predates
	// it, which then prints the typed subset as before.
	Restored map[string]int `json:"restored,omitempty"`

	// SqlMemSkipped names the SQL Memory scopes not brought back, and why.
	SqlMemSkipped []snapshotSkippedScope `json:"sqlmem_skipped,omitempty"`
}

type snapshotSkippedScope struct {
	Tenant  string `json:"tenant"`
	Scope   string `json:"scope"`
	ScopeID string `json:"scope_id"`
	Reason  string `json:"reason"`
	Tables  []struct {
		Name   string `json:"name"`
		Reason string `json:"reason"`
	} `json:"tables"`
}

// RunSnapshot — POST /v1/_snapshots. Captures a new snapshot and
// prints the minted id. Operators chain it with `snapshots export`
// to save the JSON; the bare verb just records the row in the store.
func RunSnapshot(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("snapshot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	target := fs.String("target", defaultBaseURL(), "loomcycle base URL")
	token := registerTokenFlag(fs)
	description := fs.String("description", "", "free-text label stored on snapshots.label (operator's marker)")
	includeHistory := fs.Bool("include-history", false, "add an interaction_history section; it is empty today, chats are not captured")
	since := fs.String("since", "", "RFC3339 timestamp; only honoured with --include-history")
	maxBytes := fs.Int64("max-bytes", 0, "size cap for this snapshot in bytes; 0 ⇒ the server default, 512 MiB")
	httpTimeout := fs.Duration("http-timeout", 30*time.Minute, "client-side HTTP timeout (capture reads every section; large stores need this generous)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	body, _ := json.Marshal(snapshotCreateBody{
		Label:               *description,
		IncludeHistory:      *includeHistory,
		IncludeHistorySince: *since,
		MaxBytes:            *maxBytes,
	})
	url := strings.TrimRight(*target, "/") + "/v1/_snapshots"
	rc, resp, err := doAdminRequest(http.MethodPost, url, *token, body, *httpTimeout)
	if err != nil {
		return failOp(stderr, "POST %s: %v", url, err)
	}
	if rc != 0 {
		return failPrintingBody(stderr, url, resp, rc)
	}
	var out snapshotCreateResp
	if err := json.Unmarshal(resp, &out); err != nil {
		return failOp(stderr, "decode response: %v (body: %s)", err, truncate(resp, 200))
	}
	fmt.Fprintf(stdout, "id=%s byte_size=%d schema_version=%d created_at=%s",
		out.ID, out.ByteSize, out.SchemaVersion, out.CreatedAt)
	if out.Label != "" {
		fmt.Fprintf(stdout, " label=%q", out.Label)
	}
	fmt.Fprintln(stdout)
	for _, w := range out.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", oneLine(w))
	}
	return 0
}

// RunSnapshotsList — GET /v1/_snapshots. One row per line, tab-
// separated for easy shell scripting. Operators wanting JSON use
// curl directly; this is the human-friendly path.
func RunSnapshotsList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("snapshots list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	target := fs.String("target", defaultBaseURL(), "loomcycle base URL")
	token := registerTokenFlag(fs)
	limit := fs.Int("limit", 200, "max rows returned (server cap also applies)")
	labelContains := fs.String("label-contains", "", "filter by label substring")
	httpTimeout := fs.Duration("http-timeout", 30*time.Second, "client-side HTTP timeout")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	endpoint := strings.TrimRight(*target, "/") + "/v1/_snapshots"
	q := []string{}
	if *limit > 0 {
		q = append(q, fmt.Sprintf("limit=%d", *limit))
	}
	if *labelContains != "" {
		// url.QueryEscape (stdlib) handles UTF-8 bytes correctly —
		// e.g. "é" encodes as %C3%A9, not %E9 from the codepoint.
		q = append(q, "label_contains="+url.QueryEscape(*labelContains))
	}
	if len(q) > 0 {
		endpoint += "?" + strings.Join(q, "&")
	}
	rc, resp, err := doAdminRequest(http.MethodGet, endpoint, *token, nil, *httpTimeout)
	if err != nil {
		return failOp(stderr, "GET %s: %v", endpoint, err)
	}
	if rc != 0 {
		return failPrintingBody(stderr, endpoint, resp, rc)
	}
	var out snapshotListResp
	if err := json.Unmarshal(resp, &out); err != nil {
		return failOp(stderr, "decode response: %v (body: %s)", err, truncate(resp, 200))
	}
	for _, e := range out.Entries {
		fmt.Fprintf(stdout, "%s\t%s\t%d\t%s\n", e.ID, e.CreatedAt, e.ByteSize, e.Label)
	}
	return 0
}

// RunSnapshotsExport — GET /v1/_snapshots/{id}/export. Streams the
// raw JSON envelope to stdout by default, or --out file.json. The
// server already returned canonical JSON (Capture's marshalled
// bytes) so we don't re-format.
func RunSnapshotsExport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("snapshots export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	target := fs.String("target", defaultBaseURL(), "loomcycle base URL")
	token := registerTokenFlag(fs)
	out := fs.String("out", "", "write envelope to this file instead of stdout")
	httpTimeout := fs.Duration("http-timeout", 5*time.Minute, "client-side HTTP timeout")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) < 1 {
		return fail(stderr, "snapshot id is required: `loomcycle snapshots export <snap_id>`")
	}
	id := rest[0]
	url := strings.TrimRight(*target, "/") + "/v1/_snapshots/" + id + "/export"
	rc, resp, err := doAdminRequest(http.MethodGet, url, *token, nil, *httpTimeout)
	if err != nil {
		return failOp(stderr, "GET %s: %v", url, err)
	}
	if rc != 0 {
		return failPrintingBody(stderr, url, resp, rc)
	}
	if *out != "" {
		if err := os.WriteFile(*out, resp, 0o600); err != nil {
			return failOp(stderr, "write %s: %v", *out, err)
		}
		fmt.Fprintf(stderr, "wrote %d bytes to %s\n", len(resp), *out)
		return 0
	}
	_, _ = stdout.Write(resp)
	return 0
}

// RunSnapshotsDelete — DELETE /v1/_snapshots/{id}. Idempotent on the
// server side; CLI reports 204 as success.
func RunSnapshotsDelete(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("snapshots delete", flag.ContinueOnError)
	fs.SetOutput(stderr)
	target := fs.String("target", defaultBaseURL(), "loomcycle base URL")
	token := registerTokenFlag(fs)
	httpTimeout := fs.Duration("http-timeout", 30*time.Second, "client-side HTTP timeout")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) < 1 {
		return fail(stderr, "snapshot id is required: `loomcycle snapshots delete <snap_id>`")
	}
	id := rest[0]
	url := strings.TrimRight(*target, "/") + "/v1/_snapshots/" + id
	rc, resp, err := doAdminRequest(http.MethodDelete, url, *token, nil, *httpTimeout)
	if err != nil {
		return failOp(stderr, "DELETE %s: %v", url, err)
	}
	if rc != 0 {
		return failPrintingBody(stderr, url, resp, rc)
	}
	fmt.Fprintf(stdout, "deleted id=%s\n", id)
	return 0
}

// RunRestore — POST /v1/_snapshots/{ignored}/restore with the
// {"json": <envelope>} body. The {id} path segment is ignored when
// an inline envelope is supplied. Operators use this to import an
// envelope file onto a fresh loomcycle instance.
//
// Exit codes: 0 everything was restored or already there, 1 the restore failed,
// 2 wrong use, 3 it ran but left something out (restoreIncomplete).
func RunRestore(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	target := fs.String("target", defaultBaseURL(), "loomcycle base URL")
	token := registerTokenFlag(fs)
	includeHistory := fs.Bool("include-history", false, "read the snapshot's interaction_history section; no chats are written back today")
	httpTimeout := fs.Duration("http-timeout", 3*time.Hour, "client-side HTTP timeout; the server goes on with a restore the client gave up on, and logs its result")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) < 1 {
		return fail(stderr, "envelope file is required: `loomcycle restore <file.json>`")
	}
	path := rest[0]
	// #nosec G304 -- a file named on the operator's command line
	envelope, err := os.ReadFile(path)
	if err != nil {
		// "File not found" is a user error (typo'd path) → exit 2.
		// Permission denied / I/O error is operational (disk full,
		// mounted-fs failure) → exit 1. Scripts branching on exit
		// code can distinguish "fix the path" from "fix the host".
		if errors.Is(err, iofs.ErrNotExist) {
			return fail(stderr, "read %s: %v", path, err)
		}
		return failOp(stderr, "read %s: %v", path, err)
	}
	body, _ := json.Marshal(snapshotRestoreBody{
		IncludeHistory: *includeHistory,
		JSON:           json.RawMessage(envelope),
	})
	url := strings.TrimRight(*target, "/") + "/v1/_snapshots/inline/restore"
	rc, resp, err := doAdminRequest(http.MethodPost, url, *token, body, *httpTimeout)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			fmt.Fprintln(stderr, "loomcycle: no answer in time. If the server has begun the restore it goes on, and logs \"snapshot restore finished\" with the result.")
		}
		return failOp(stderr, "POST %s: %v", url, err)
	}
	if rc != 0 {
		return failPrintingBody(stderr, url, resp, rc)
	}
	var out snapshotRestoreResp
	if err := json.Unmarshal(resp, &out); err != nil {
		return failOp(stderr, "decode response: %v (body: %s)", err, truncate(resp, 200))
	}
	if len(out.Restored) > 0 {
		// Same key=value form and the same names as the typed line below, so
		// a script reading memory=N still does; the map adds the rest. The
		// counts of rows a restore held back print on their own line, and only
		// when there is one: under "restored" they read as successes.
		keys := make([]string, 0, len(out.Restored))
		for k := range out.Restored {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Fprint(stdout, "restored")
		var held []string
		for _, k := range keys {
			if k == "code_defs" {
				continue // what the target holds now, not what was restored; a warning says what to check
			}
			if heldBackCounter(k) {
				if out.Restored[k] > 0 {
					held = append(held, k)
				}
				continue
			}
			fmt.Fprintf(stdout, " %s=%d", k, out.Restored[k])
		}
		fmt.Fprintln(stdout)
		if len(held) > 0 {
			fmt.Fprint(stdout, "not restored")
			for _, k := range held {
				fmt.Fprintf(stdout, " %s=%d", k, out.Restored[k])
			}
			fmt.Fprintln(stdout)
		}
	} else {
		fmt.Fprintf(stdout, "restored agent_defs=%d agent_def_active=%d memory=%d channel_messages=%d channel_cursors=%d evaluations=%d paused_runs=%d transcript_events=%d synthesized_sessions=%d\n",
			out.AgentDefsRestored, out.AgentDefActiveRestored, out.MemoryRestored,
			out.ChannelMessagesRestored, out.ChannelCursorsRestored, out.EvaluationsRestored,
			out.PausedRunsRestored, out.TranscriptEventsRestored, out.SynthesizedSessions)
	}
	for _, s := range out.SqlMemSkipped {
		// A table's name is an agent's own text.
		tables := make([]string, len(s.Tables))
		for i, t := range s.Tables {
			tables[i] = fmt.Sprintf("%q (%s)", t.Name, oneLine(t.Reason))
		}
		why := oneLine(s.Reason)
		if len(tables) > 0 {
			why += ": " + strings.Join(tables, ", ")
		}
		fmt.Fprintf(stdout, "not restored sqlmem scope %s/%s/%s: %s\n", oneLine(s.Tenant), oneLine(s.Scope), oneLine(s.ScopeID), why)
	}
	for _, w := range out.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", oneLine(w))
	}
	if left := restoreIncomplete(out); left != "" {
		fmt.Fprintf(stderr, "loomcycle: the restore left something out: %s\n", left)
		return exitRestoreIncomplete
	}
	return 0
}

// exitRestoreIncomplete is RunRestore's code for a restore that ran and left
// something out; the errors are 1 and 2.
const exitRestoreIncomplete = 3

// restoreIncomplete lists the counts of what a restore skipped or failed to write,
// "" when there are none. A row this host's rules refused does not count: that is
// the restore doing its work. Nor does a workspace: the count includes those the
// target already holds, as every second restore of a snapshot finds them.
func restoreIncomplete(out snapshotRestoreResp) string {
	var left []string
	for k, n := range out.Restored {
		if n > 0 && k != "workspaces_skipped" && (strings.HasSuffix(k, "_skipped") || strings.HasSuffix(k, "_failed")) {
			left = append(left, fmt.Sprintf("%s=%d", k, n))
		}
	}
	sort.Strings(left)
	return strings.Join(left, " ")
}

// oneLine escapes what could forge a line of output or drive the terminal: the
// server's warnings quote names and errors that hold an agent's own text.
func oneLine(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsPrint(r) {
			b.WriteRune(r)
			continue
		}
		q := strconv.QuoteRune(r)
		b.WriteString(q[1 : len(q)-1])
	}
	return b.String()
}

// heldBackCounter reports whether a `restored` map key counts rows the restore
// held back rather than wrote live: a refused definition or active pointer
// (`*_refused`), a workspace, team channel row or SQL Memory scope left out
// (`*_skipped`), a SQL Memory scope an error stopped (`*_failed`), or a trigger written disabled because the snapshot stripped
// its literal credentials. The web UI's restoreSummary.ts splits the map the
// same way.
func heldBackCounter(key string) bool {
	return strings.HasSuffix(key, "_refused") || strings.HasSuffix(key, "_skipped") || strings.HasSuffix(key, "_failed") || key == "defs_disabled_for_credentials"
}
