package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHost_ReportsTheExitCodeAndCombinedOutput(t *testing.T) {
	h := &Host{}
	res, err := h.Exec(context.Background(), ExecRequest{Dir: t.TempDir(), Command: "echo out; echo err >&2; exit 3", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || res.TimedOut || res.Truncated {
		t.Errorf("result = %+v, want exit 3, not timed out, not truncated", res)
	}
	if got := string(res.Output); !strings.Contains(got, "out\n") || !strings.Contains(got, "err\n") {
		t.Errorf("output = %q, want both streams", got)
	}
}

func TestHost_RunsInTheGivenDirectoryWithAScrubbedEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOOMCYCLE_TEST_SECRET_TOKEN", "not-for-the-child")
	res, err := (&Host{}).Exec(context.Background(), ExecRequest{Dir: dir, Command: "pwd -P; env", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(dir)
	if !strings.HasPrefix(string(res.Output), real+"\n") {
		t.Errorf("output = %q, want it to start in %s", res.Output, real)
	}
	if strings.Contains(string(res.Output), "LOOMCYCLE_TEST_SECRET_TOKEN") {
		t.Errorf("the worker's environment reached the command: %q", res.Output)
	}
}

// The timeout kills the whole process group: a child the command put in the
// background dies with it, so nothing the command started outlives the call.
func TestHost_TimeoutKillsTheWholeProcessGroup(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	res, err := (&Host{}).Exec(context.Background(), ExecRequest{Dir: dir,
		Command: "(sleep 1; touch survived) & sleep 30", Timeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || res.ExitCode != -1 {
		t.Errorf("result = %+v, want timed out with exit -1", res)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Errorf("Exec took %v, want it to end at the timeout", el)
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "survived")); err == nil {
		t.Error("a background child of the command outlived the timeout")
	}
}

func TestHost_OutputIsCutAtTheBoundWithAMarker(t *testing.T) {
	res, err := (&Host{MaxOutput: 1000}).Exec(context.Background(), ExecRequest{Dir: t.TempDir(),
		Command: "head -c 5000 /dev/zero | tr '\\0' x", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || res.ExitCode != 0 {
		t.Fatalf("result = truncated %v exit %d, want truncated and exit 0", res.Truncated, res.ExitCode)
	}
	if !strings.HasPrefix(string(res.Output), strings.Repeat("x", 1000)+"\n[output truncated at 1000 bytes]") {
		t.Errorf("output = %q", res.Output)
	}
}

func TestHost_AllowlistRefusesAnUnlistedCommandAndShellControl(t *testing.T) {
	h := &Host{Commands: []string{"echo"}}
	dir := t.TempDir()
	for _, c := range []string{"ls", "echo hi; touch x", "echo hi && touch x", "echo $(touch x)", "echo hi > x", "echo `touch x`"} {
		_, err := h.Exec(context.Background(), ExecRequest{Dir: dir, Command: c, Timeout: 5 * time.Second})
		if !errors.Is(err, ErrRefused) {
			t.Errorf("%q: err = %v, want ErrRefused", c, err)
		}
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("a refused command ran: the directory holds %d entries", len(ents))
	}
	res, err := h.Exec(context.Background(), ExecRequest{Dir: dir, Command: "echo listed", Timeout: 5 * time.Second})
	if err != nil || string(res.Output) != "listed\n" {
		t.Errorf("a listed command: %q, %v", res.Output, err)
	}
}

func TestHost_CancelledCallerEndsTheCommand(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	_, err := (&Host{}).Exec(ctx, ExecRequest{Dir: t.TempDir(), Command: "sleep 30", Timeout: time.Minute})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// ExecRequest.Env reaches the command beside the scrubbed environment, and
// adds nothing of the worker's own.
func TestHost_ExecAddsTheRequestsEnvironment(t *testing.T) {
	t.Setenv("LOOMCYCLE_TEST_SECRET_TOKEN", "not-for-the-child")
	res, err := (&Host{}).Exec(context.Background(), ExecRequest{Dir: t.TempDir(), Command: "env", Timeout: 5 * time.Second,
		Env: []string{"LOOMCYCLE_LINK_URL=http://127.0.0.1:1/s"}})
	if err != nil {
		t.Fatal(err)
	}
	out := string(res.Output)
	if !strings.Contains(out, "LOOMCYCLE_LINK_URL=http://127.0.0.1:1/s\n") || strings.Contains(out, "LOOMCYCLE_TEST_SECRET_TOKEN") {
		t.Errorf("env = %q, want the request's variable and none of the worker's", out)
	}
}

// An added variable must be NAME=value and may not replace one the scrubbed
// environment sets (PATH, HOME): such a command is refused before it runs.
func TestHost_ExecRefusesAMalformedOrOverridingVariable(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	for _, kv := range []string{"PATH=/tmp/evil", "HOME=/tmp/evil", "LD_PRELOAD=/tmp/evil.so", "NOT A NAME=x", "NOEQUALS", "-flag=x"} {
		_, err := (&Host{}).Exec(context.Background(), ExecRequest{Dir: dir, Command: "touch " + marker, Timeout: 5 * time.Second, Env: []string{kv}})
		if !errors.Is(err, ErrRefused) {
			t.Errorf("%q: err = %v, want ErrRefused", kv, err)
		}
		if _, serr := os.Stat(marker); serr == nil {
			t.Fatalf("%q: the refused command ran", kv)
		}
	}
}

// PathPrefix puts the worker's folder first on PATH, before what the
// scrubbed environment carries, for exec and for a started program alike;
// a folder PATH cannot name is refused before anything runs.
func TestHost_PathPrefixGoesFirstOnPath(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	bin := t.TempDir()
	res, err := (&Host{}).Exec(context.Background(), ExecRequest{Dir: t.TempDir(), Command: `printf '%s' "$PATH"`, Timeout: 5 * time.Second, PathPrefix: bin})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(res.Output); got != bin+":/usr/bin:/bin" {
		t.Errorf("exec PATH = %q, want %q first", got, bin)
	}
	p, err := (&Host{}).Start(context.Background(), StartRequest{Dir: t.TempDir(), Root: t.TempDir(), Argv: []string{"/bin/sh", "-c", `printf '%s' "$PATH"`}, PathPrefix: bin})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(p.Stdout())
	<-p.Done()
	if got := string(b); got != bin+":/usr/bin:/bin" {
		t.Errorf("start PATH = %q, want %q first", got, bin)
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	for _, bad := range []string{"relative/bin", "/a/../b", "/a:/b", "/a\n"} {
		if _, err := (&Host{}).Exec(context.Background(), ExecRequest{Dir: dir, Command: "touch " + marker, Timeout: 5 * time.Second, PathPrefix: bad}); !errors.Is(err, ErrRefused) {
			t.Errorf("exec with PathPrefix %q: err = %v, want ErrRefused", bad, err)
		}
		if _, err := (&Host{}).Start(context.Background(), StartRequest{Dir: dir, Root: dir, Argv: []string{"/bin/sh", "-c", "touch " + marker}, PathPrefix: bad}); !errors.Is(err, ErrRefused) {
			t.Errorf("start with PathPrefix %q: err = %v, want ErrRefused", bad, err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a refused command ran")
	}
}
