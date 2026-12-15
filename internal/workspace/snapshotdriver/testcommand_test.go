package snapshotdriver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

// driverCommand runs snapshot.py for a test. By default on the host, with
// python3 and a local Chrome or Chromium (LOOMCYCLE_TEST_CHROME, else the
// usual places). A host browser the driver cannot drive makes the tests hang
// or fail, so LOOMCYCLE_TEST_SNAPSHOT_IMAGE, when set, runs the driver inside
// that image instead: the browser session image built with
// `docker build -f Dockerfile.workspace --target browser`, whose Chromium is
// the one a worker runs the driver with. The checked-out snapshot.py is
// mounted read-only, so the test runs the driver as it is in the tree, not
// the copy baked into the image.
//
// internal/tools/builtin/surface_snapshot_driver_test.go holds a copy of
// this helper for the Surface tool's tests; change both together. (It lives
// in test files so no runtime package carries test-only process starts.)

// testImageEnv names the browser session image to run the driver in.
const testImageEnv = "LOOMCYCLE_TEST_SNAPSHOT_IMAGE"

// imageRef is what testImageEnv may hold: a docker image reference, which
// cannot start with "-" and so cannot be read as a flag.
var imageRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]*$`)

// mountedDriver is where snapshot.py is mounted inside the image.
const mountedDriver = "/loomcycle-test/snapshot.py"

// driverCommand returns the command that runs the driver with args (the
// driver's own arguments, from <width> on), for the caller to give its stdin
// and run. It skips the test when the driver cannot run here: with
// testImageEnv unset, no python3 or no Chrome or Chromium; with it set, no
// docker or an image docker does not have.
func driverCommand(t testing.TB, args ...string) *exec.Cmd {
	t.Helper()
	// A test runs in its package's directory.
	driver, err := filepath.Abs("snapshot.py")
	if err != nil {
		t.Fatalf("the driver: %v", err)
	}
	if image := os.Getenv(testImageEnv); image != "" {
		if !imageRef.MatchString(image) {
			t.Skipf("%s=%q is not an image reference docker can run", testImageEnv, image)
		}
		if _, err := exec.LookPath("docker"); err != nil {
			t.Skipf("%s=%s but no docker on PATH: %v", testImageEnv, image, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", image).CombinedOutput(); err != nil {
			t.Skipf("%s=%s, which docker cannot run: %v: %s", testImageEnv, image, err, out)
		}
		// The browser is the image's own chromium, never a host path; the
		// container's environment is its own, so nothing of the host's leaks in.
		docker := []string{"run", "--rm", "-i", "--shm-size=256m",
			"-v", driver + ":" + mountedDriver + ":ro",
			"-e", "LOOMCYCLE_SNAPSHOT_BROWSER=chromium",
			"-e", testSnapshotTotalEnv,
			image, "python3", mountedDriver}
		return exec.Command("docker", append(docker, args...)...)
	}
	chrome := findTestChrome()
	if _, err := exec.LookPath("python3"); chrome == "" || err != nil {
		t.Skipf("no python3, or no Chrome or Chromium (set LOOMCYCLE_TEST_CHROME, or %s to a browser session image)", testImageEnv)
	}
	cmd := exec.Command("python3", append([]string{driver}, args...)...)
	cmd.Env = append(os.Environ(), "LOOMCYCLE_SNAPSHOT_BROWSER="+chrome, testSnapshotTotalEnv)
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

// testSnapshotTotalEnv gives a test's snapshot two minutes in place of the
// driver's 40 s: a hosted CI runner busy with -race suites can starve the
// browser past the production budget, with nothing wrong in the page.
const testSnapshotTotalEnv = "LOOMCYCLE_SNAPSHOT_TEST_TOTAL_S=120"
