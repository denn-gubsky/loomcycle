package postgres

import (
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// releasedMigrationsFile records the Postgres migration versions the latest release
// shipped, as ranges ("0001-0118"), one per line. The release notes PR rewrites it.
const releasedMigrationsFile = "released_migrations.txt"

// readReleasedMigrations parses releasedMigrationsFile into the set of versions.
func readReleasedMigrations(t *testing.T) map[int]bool {
	t.Helper()
	b, err := os.ReadFile(releasedMigrationsFile)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		lo, hi, isRange := strings.Cut(line, "-")
		if !isRange {
			hi = lo
		}
		a, err1 := strconv.Atoi(lo)
		z, err2 := strconv.Atoi(hi)
		if err1 != nil || err2 != nil || a > z {
			t.Fatalf("%s: %q is not a version or a range of versions", releasedMigrationsFile, line)
		}
		for v := a; v <= z; v++ {
			out[v] = true
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s names no version", releasedMigrationsFile)
	}
	return out
}

// TestMigrations_EveryNewVersionIsAboveTheLastReleasedOne: golang-migrate applies only
// versions above the highest one a database has, so a migration that lands with a
// number at or below the last released one — filling a gap such as 0120, or taken by
// two parallel PRs and renumbered down — is skipped on every existing database
// (code review 2026-11-29, H-5). Every version the release did not ship must be above
// the highest one it did, and every version it shipped must still be here.
func TestMigrations_EveryNewVersionIsAboveTheLastReleasedOne(t *testing.T) {
	released := readReleasedMigrations(t)
	last := 0
	for v := range released {
		last = max(last, v)
	}
	entries, err := migrationsFS.ReadDir(migrationsSubdir)
	if err != nil {
		t.Fatal(err)
	}
	name := regexp.MustCompile(`^(\d+)_[a-z0-9_]+\.up\.sql$`)
	onDisk := map[int]bool{}
	for _, e := range entries {
		if m := name.FindStringSubmatch(e.Name()); m != nil {
			v, _ := strconv.Atoi(m[1])
			onDisk[v] = true
		}
	}
	var versions []int
	for v := range onDisk {
		versions = append(versions, v)
	}
	sort.Ints(versions)
	for _, v := range versions {
		if !released[v] && v <= last {
			t.Errorf("migration %04d is new since the last release but not above its highest version %04d: "+
				"an existing database would skip it; take the next number above %04d", v, last, last)
		}
	}
	for v := range released {
		if !onDisk[v] {
			t.Errorf("migration %04d shipped in the last release and is gone: a released migration is never removed or renumbered", v)
		}
	}
}
