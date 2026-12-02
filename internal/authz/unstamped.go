package authz

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// UnstampedLogEnv names the file a test binary's guard (authztest.Main) has
// ModeOf record each unstamped evaluation in. A path that reaches an
// evaluation without a stamped mode is decided under the floor (ModeOf), which
// hides a surface that forgot to stamp; in tests that is a failure. Only a
// test binary reads it: outside one, noteUnstamped returns at once.
const UnstampedLogEnv = "LOOMCYCLE_TEST_AUTHZ_UNSTAMPED_LOG"

// noteUnstamped appends the caller's stack, one line, to the guard's file.
// A file rather than a panic: an evaluation inside a server handler or a
// run's goroutine is behind a recover, and a panic there would be swallowed
// or turned into a hang.
func noteUnstamped() {
	if !testing.Testing() {
		return
	}
	path := os.Getenv(UnstampedLogEnv)
	if path == "" {
		return
	}
	pcs := make([]uintptr, 48)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	var b strings.Builder
	for {
		f, more := frames.Next()
		if !strings.HasPrefix(f.Function, "runtime.") && !strings.HasPrefix(f.Function, "testing.") {
			if b.Len() > 0 {
				b.WriteString(" <- ")
			}
			file := f.File
			if i := strings.Index(file, "/internal/"); i >= 0 {
				file = file[i+1:]
			}
			b.WriteString(file + ":" + strconv.Itoa(f.Line))
		}
		if !more {
			break
		}
	}
	b.WriteByte('\n')
	// #nosec G304 G703 -- reached only under go test (testing.Testing()); the path is a temp file authztest.Main creates for this test binary, never request input
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = fh.WriteString(b.String())
	_ = fh.Close()
}
