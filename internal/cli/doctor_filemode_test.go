package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestDoctor_DataDirOpenToOthers_Warns: the data directory holds transcripts,
// token hashes and sealed credentials. One loomcycle did not create keeps the
// mode it had, so on a shared machine other users could read it (E-6). doctor
// says so; it does not change the mode (the directory may be a shared volume).
func TestDoctor_DataDirOpenToOthers_Warns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	stub := &stubConfig{providers: []string{}}
	withTempHome(t)
	stub.backend, stub.dataDir, stub.listen = "sqlite", t.TempDir(), freePort(t)
	if err := os.Chmod(stub.dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	withStubLoader(t, stub)
	withEnv(t, "LOOMCYCLE_AUTH_TOKEN", "x")
	configDir := filepath.Join(os.Getenv("HOME"), ".config", "loomcycle")
	_ = os.MkdirAll(configDir, 0o755)
	_ = os.WriteFile(filepath.Join(configDir, "loomcycle.yaml"), []byte("p"), 0o644)
	authEnv := filepath.Join(configDir, "auth.env")
	if err := os.WriteFile(authEnv, []byte("# no vars\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(authEnv, 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr strings.Builder
	code := RunDoctor(nil, &stdout, &stderr)
	out := stdout.String()
	if code != 0 {
		t.Errorf("a loose mode is a WARN, not a FAIL; exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "[WARN]  Data directory permissions") || !strings.Contains(out, "0755") {
		t.Errorf("no WARN for the 0755 data directory:\n%s", out)
	}
	if !strings.Contains(out, "[WARN]  auth.env permissions") || !strings.Contains(out, "0644") {
		t.Errorf("no WARN for the 0644 auth.env:\n%s", out)
	}
	if info, _ := os.Stat(stub.dataDir); info.Mode().Perm() != 0o755 {
		t.Errorf("doctor changed the data directory's mode to %o", info.Mode().Perm())
	}

	// Closed to others: no WARN.
	if err := os.Chmod(stub.dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(authEnv, 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	RunDoctor(nil, &stdout, &stderr)
	if out := stdout.String(); strings.Contains(out, "[WARN]  Data directory permissions") || strings.Contains(out, "[WARN]  auth.env permissions") {
		t.Errorf("WARN for modes closed to others:\n%s", stdout.String())
	}
}
