package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The help topic's export command must work as an operator types it: the flag
// parser stops at the first positional argument, so a --out written after the
// id is ignored and the envelope goes to the terminal.
func TestRunSnapshotsExport_HelpTopicCommandWritesFile(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "help", "builtin", "pause-resume-snapshot.md"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("`loomcycle snapshots export ([^`]*--out[^`]*)`").FindSubmatch(doc)
	if m == nil {
		t.Fatal("the help topic no longer shows `loomcycle snapshots export ... --out ...`")
	}
	srv := stubServer(t, "GET", "/v1/_snapshots/snap_1/export", 200, `{"schema_version":1}`, nil)
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "file.json")
	args := []string{"--target", srv.URL}
	for _, a := range strings.Fields(string(m[1])) {
		switch a {
		case "<id>":
			a = "snap_1"
		case "file.json":
			a = out
		}
		args = append(args, a)
	}
	var stdout, stderr bytes.Buffer
	if rc := RunSnapshotsExport(args, &stdout, &stderr); rc != 0 {
		t.Fatalf("rc = %d, stderr = %q", rc, stderr.String())
	}
	if _, err := os.Stat(out); err != nil {
		t.Errorf("`snapshots export %s` did not write the file: %v (stdout = %q)", m[1], err, stdout.String())
	}
}
