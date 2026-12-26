package authguard_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var throttleCall = regexp.MustCompile(`\.AuthThrottle(Get|RecordFailure)\(`)

// Every sign-in limit is read and written by this package, so a rule that
// looks across them has one place to go.
func TestCensus_OnlyTheGuardTouchesTheSignInCounts(t *testing.T) {
	root := filepath.Join("..", "..")
	found := 0
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			src, err := os.ReadFile(path)
			if err != nil || !throttleCall.Match(src) || strings.HasPrefix(rel, "internal/store/") {
				return err
			}
			// serverStore hands the guard the server's store.
			if rel == "internal/api/http/bearer_throttle.go" {
				return nil
			}
			if strings.HasPrefix(rel, "internal/authguard/") {
				found++
				return nil
			}
			t.Errorf("%s uses the sign-in counts directly: go through authguard (Held, Count, Spend)", rel)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if found == 0 {
		t.Error("the guard no longer matches the pattern this test looks for")
	}
}
