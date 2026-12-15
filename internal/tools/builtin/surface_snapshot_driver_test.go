package builtin

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

// A copy of internal/workspace/snapshotdriver/testcommand_test.go's helper
// (see there for LOOMCYCLE_TEST_SNAPSHOT_IMAGE); change both together. It
// lives in test files so no runtime package carries test-only process starts.

// snapshotDriverPath is the driver, relative to this package. A literal path,
// so CI's test selector (scripts/ci/affected) reruns these tests when
// snapshot.py changes.
var snapshotDriverPath = filepath.Join("..", "..", "workspace", "snapshotdriver", "snapshot.py")

// snapshotImageEnv names the browser session image to run the driver in.
const snapshotImageEnv = "LOOMCYCLE_TEST_SNAPSHOT_IMAGE"

// snapshotImageRef is what snapshotImageEnv may hold: a docker image
// reference, which cannot start with "-" and so cannot be read as a flag.
var snapshotImageRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]*$`)

// snapshotMountedDriver is where snapshot.py is mounted inside the image.
const snapshotMountedDriver = "/loomcycle-test/snapshot.py"

// snapshotDriverCommand returns the command that runs the driver with args
// (the driver's own arguments, from <width> on), for the caller to give its
// stdin and run. It skips the test when the driver cannot run here.
func snapshotDriverCommand(t testing.TB, args ...string) *exec.Cmd {
	t.Helper()
	driver, err := filepath.Abs(snapshotDriverPath)
	if err != nil {
		t.Fatalf("the driver: %v", err)
	}
	if _, err := os.Stat(driver); err != nil {
		t.Fatalf("the driver: %v", err)
	}
	if image := os.Getenv(snapshotImageEnv); image != "" {
		if !snapshotImageRef.MatchString(image) {
			t.Skipf("%s=%q is not an image reference docker can run", snapshotImageEnv, image)
		}
		if _, err := exec.LookPath("docker"); err != nil {
			t.Skipf("%s=%s but no docker on PATH: %v", snapshotImageEnv, image, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", image).CombinedOutput(); err != nil {
			t.Skipf("%s=%s, which docker cannot run: %v: %s", snapshotImageEnv, image, err, out)
		}
		// The browser is the image's own chromium, never a host path.
		docker := []string{"run", "--rm", "-i", "--shm-size=256m",
			"-v", driver + ":" + snapshotMountedDriver + ":ro",
			"-e", "LOOMCYCLE_SNAPSHOT_BROWSER=chromium",
			"-e", testSnapshotTotalEnv,
			image, "python3", snapshotMountedDriver}
		return exec.Command("docker", append(docker, args...)...)
	}
	chrome := findSnapshotTestChrome()
	if _, err := exec.LookPath("python3"); chrome == "" || err != nil {
		t.Skipf("no python3, or no Chrome or Chromium (set LOOMCYCLE_TEST_CHROME, or %s to a browser session image)", snapshotImageEnv)
	}
	cmd := exec.Command("python3", append([]string{driver}, args...)...)
	cmd.Env = append(os.Environ(), "LOOMCYCLE_SNAPSHOT_BROWSER="+chrome, testSnapshotTotalEnv)
	return cmd
}

// findSnapshotTestChrome returns a local Chrome or Chromium:
// LOOMCYCLE_TEST_CHROME, else the usual places; "" when there is none.
func findSnapshotTestChrome() string {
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

// testSnapshotTotalEnv gives a test's snapshot two minutes in place of the
// driver's 40 s: a hosted CI runner busy with -race suites can starve the
// browser past the production budget, with nothing wrong in the page.
const testSnapshotTotalEnv = "LOOMCYCLE_SNAPSHOT_TEST_TOTAL_S=120"
