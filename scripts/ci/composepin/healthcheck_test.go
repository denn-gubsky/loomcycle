package composepin

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// pgHealthcheck is a health check line that runs pg_isready, active or
// commented out.
var pgHealthcheck = regexp.MustCompile(`^\s*#?\s*test:.*\bpg_isready\b`)

// TestComposeHealthchecks_EveryPgIsreadyAsksOverTCP: while the postgres image
// initialises an empty data directory it runs a temporary server that listens
// on the unix socket only. pg_isready without -h passes against it, so a
// service that waits for "healthy" and connects over TCP is refused and the
// first `up` fails.
//
// The shell scripts are walked too: the load tests write compose files from
// them. "Every" in the name puts it in scripts/ci/census-tests.sh.
func TestComposeHealthchecks_EveryPgIsreadyAsksOverTCP(t *testing.T) {
	checks := 0
	err := filepath.WalkDir(repoRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != repoRoot && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !composeName.MatchString(d.Name()) && filepath.Ext(p) != ".sh" {
			return nil
		}
		raw, err := os.ReadFile(p) // #nosec G304 -- a path from walking the repository
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(repoRoot, p)
		for i, line := range strings.Split(string(raw), "\n") {
			if !pgHealthcheck.MatchString(line) {
				continue
			}
			checks++
			if !strings.Contains(line, "pg_isready -h 127.0.0.1 ") {
				t.Errorf("%s:%d: use `pg_isready -h 127.0.0.1`: %s", rel, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// A walk that found nothing (a moved root) would pass.
	if checks == 0 {
		t.Fatal("no pg_isready health check found")
	}
}
