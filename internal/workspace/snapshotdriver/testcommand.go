package snapshotdriver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// This file serves tests only: the driver's own and the Surface tool's
// (internal/tools/builtin), which draw a real picture. No runtime code
// imports this package. Importing it is also what makes CI's test selector
// (scripts/ci/affected) rerun those tests when snapshot.py changes.
//
// By default the driver runs on the host with python3 and a local Chrome or
// Chromium (LOOMCYCLE_TEST_CHROME, else the usual places). A host browser the
// driver cannot drive makes those tests hang or fail, so
// LOOMCYCLE_TEST_SNAPSHOT_IMAGE, when set, runs the driver inside that image
// instead: the browser session image built with
// `docker build -f Dockerfile.workspace --target browser`, whose Chromium is
// the one a worker runs the driver with. The source tree's snapshot.py is
// mounted read-only, so the test runs the driver as checked out, not the
// copy baked into the image.

// TestImageEnv names the browser session image to run the driver in.
const TestImageEnv = "LOOMCYCLE_TEST_SNAPSHOT_IMAGE"

// mountedDriver is where snapshot.py is mounted inside the image.
const mountedDriver = "/loomcycle-test/snapshot.py"

// TestCommand returns the command that runs the driver with args (the
// driver's own arguments, from <width> on), for the caller to give its stdin
// and run. It skips the test when the driver cannot run here: with
// TestImageEnv unset, no python3 or no Chrome or Chromium; with it set, no
// docker or an image docker does not have.
func TestCommand(t testing.TB, args ...string) *exec.Cmd {
	t.Helper()
	driver := driverPath(t)
	if image := os.Getenv(TestImageEnv); image != "" {
		cli, err := exec.LookPath("docker")
		if err != nil {
			t.Skipf("%s=%s but no docker on PATH: %v", TestImageEnv, image, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, cli, "image", "inspect", "--format", "{{.Id}}", image).CombinedOutput(); err != nil {
			t.Skipf("%s=%s, which docker cannot run: %v: %s", TestImageEnv, image, err, out)
		}
		// The browser is the image's own chromium, never a host path; the
		// container's environment is its own, so nothing of the host's leaks in.
		docker := []string{"run", "--rm", "-i", "--shm-size=256m",
			"-v", driver + ":" + mountedDriver + ":ro",
			"-e", "LOOMCYCLE_SNAPSHOT_BROWSER=chromium",
			image, "python3", mountedDriver}
		return exec.Command(cli, append(docker, args...)...)
	}
	chrome := findTestChrome()
	py, err := exec.LookPath("python3")
	if chrome == "" || err != nil {
		t.Skipf("no python3, or no Chrome or Chromium (set LOOMCYCLE_TEST_CHROME, or %s to a browser session image)", TestImageEnv)
	}
	cmd := exec.Command(py, append([]string{driver}, args...)...)
	cmd.Env = append(os.Environ(), "LOOMCYCLE_SNAPSHOT_BROWSER="+chrome)
	return cmd
}

// findTestChrome returns a local Chrome or Chromium: LOOMCYCLE_TEST_CHROME,
// else the usual places; "" when there is none.
func findTestChrome() string {
	if p := os.Getenv("LOOMCYCLE_TEST_CHROME"); p != "" {
		return p
	}
	for _, p := range []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Chromium.app/Contents/MacOS/Chromium"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	for _, n := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

// driverPath is snapshot.py's absolute path, found from this file's place in
// the source tree, so it does not depend on the test's working directory.
// Tests build from source, where runtime.Caller names the file.
func driverPath(t testing.TB) string {
	t.Helper()
	_, here, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("snapshotdriver: cannot locate its own source file")
	}
	p := filepath.Join(filepath.Dir(here), "snapshot.py")
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("snapshotdriver: the driver: %v", err)
	}
	return p
}
