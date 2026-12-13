//go:build linux

package main

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// A helper process: marks itself non-dumpable when asked (as the core does
// at start), then starts a child under the same uid that tries to read the
// helper's environment through /proc, and reports what the child got.
func TestHelperProcess_ChildReadsParentEnviron(t *testing.T) {
	if os.Getenv("LC_DUMPABLE_HELPER") != "1" {
		t.Skip("helper process only")
	}
	if os.Getenv("LC_DUMPABLE_MARK") == "1" {
		if err := markNonDumpable(); err != nil {
			os.Stdout.WriteString("MARK-FAILED " + err.Error())
			os.Exit(3)
		}
	}
	out, err := exec.Command("cat", "/proc/"+strconv.Itoa(os.Getpid())+"/environ").CombinedOutput()
	if err != nil {
		os.Stdout.WriteString("READ-REFUSED")
		os.Exit(0)
	}
	if strings.Contains(string(out), "LC_DUMPABLE_CANARY=") {
		os.Stdout.WriteString("READ-OK")
		os.Exit(0)
	}
	os.Stdout.WriteString("READ-OTHER")
	os.Exit(0)
}

// TestMarkNonDumpable_ChildCannotReadTheCoreEnvironment: a stdio MCP server or
// a helper runs as the core's own uid, and on Linux could read every secret in
// the core's environment from /proc/<core>/environ (D-N4). Marked
// non-dumpable, the core's /proc files refuse a same-uid process.
func TestMarkNonDumpable_ChildCannotReadTheCoreEnvironment(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any process's environ (CAP_SYS_PTRACE); run as a normal user")
	}
	run := func(mark string) string {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess_ChildReadsParentEnviron$", "-test.count=1")
		cmd.Env = append(os.Environ(), "LC_DUMPABLE_HELPER=1", "LC_DUMPABLE_MARK="+mark, "LC_DUMPABLE_CANARY=1")
		out, _ := cmd.Output()
		return strings.TrimSpace(string(out))
	}
	if got := run("0"); !strings.Contains(got, "READ-OK") {
		t.Fatalf("control: an unmarked helper's child should read its environ, got %q", got)
	}
	if got := run("1"); !strings.Contains(got, "READ-REFUSED") {
		t.Errorf("a non-dumpable core's child read its environment: %q", got)
	}
}
