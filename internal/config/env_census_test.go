package config

import (
	"bytes"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// envCensusExempt names LOOMCYCLE_* string literals in the Go sources that are
// NOT knobs an operator sets on the runtime, each with the reason. Everything
// else the census finds must be documented in docs/configuration/. Keep this
// list short: a name the runtime reads belongs in the docs, not here.
var envCensusExempt = map[string]string{
	// `loomcycle import claude-code` pre-allows these names in its advisory
	// ${VAR} rewrite check; they are suggestions for the operator's own
	// env_allowlist, never read by loomcycle itself.
	"LOOMCYCLE_ANTHROPIC_API_KEY":  "importer's advisory ${} allowlist, not read",
	"LOOMCYCLE_OPENAI_API_KEY":     "importer's advisory ${} allowlist, not read",
	"LOOMCYCLE_GEMINI_API_KEY":     "importer's advisory ${} allowlist, not read",
	"LOOMCYCLE_DEEPSEEK_API_KEY":   "importer's advisory ${} allowlist, not read",
	"LOOMCYCLE_GITHUB_TOKEN":       "importer's advisory ${} allowlist, not read",
	"LOOMCYCLE_GITLAB_TOKEN":       "importer's advisory ${} allowlist, not read",
	"LOOMCYCLE_SLACK_BOT_TOKEN":    "importer's advisory ${} allowlist, not read",
	"LOOMCYCLE_TELEGRAM_BOT_TOKEN": "importer's advisory ${} allowlist, not read",
	"LOOMCYCLE_DISCORD_BOT_TOKEN":  "importer's advisory ${} allowlist, not read",
	"LOOMCYCLE_NOTION_API_KEY":     "importer's advisory ${} allowlist, not read",
	"LOOMCYCLE_TAVILY_API_KEY":     "importer's advisory ${} allowlist, not read",
	"LOOMCYCLE_BRAVE_API_KEY":      "importer's advisory ${} allowlist, not read",
	// The container engine's tests share a helper outside _test.go files
	// (internal/workspace/workspacetest); CI sets it so a skip there fails.
	"LOOMCYCLE_REQUIRE_DOCKER": "test harness switch, not a runtime setting",
	// authztest.Main points it at the file ModeOf records an unstamped
	// evaluation in; read only inside a test binary (testing.Testing).
	"LOOMCYCLE_TEST_AUTHZ_UNSTAMPED_LOG": "test harness switch, not a runtime setting",
	"LOOMCYCLE_TEST_STORE_PG_DSN":        "test harness switch, not a runtime setting",
}

// envNameLiteral is a whole string literal that is a LOOMCYCLE_* name. A name
// built at run time ("LOOMCYCLE_" + x) is invisible to this census; none of
// the runtime's reads do that today, and a prefix literal ends in "_" and so
// does not match.
var envNameLiteral = regexp.MustCompile(`^LOOMCYCLE_[A-Z0-9_]*[A-Z0-9]$`)

// envNamesInSources returns each LOOMCYCLE_* string literal of the non-test
// sources of cmd/ and internal/, with one file it appears in. Four tests read
// it, and reading every source is the slowest thing in this package, so the
// walk runs once. The map is shared: do not write to it.
func envNamesInSources(t *testing.T) map[string]string {
	t.Helper()
	found, err := walkSourcesForEnvNames()
	if err != nil {
		t.Fatalf("walk the sources: %v", err)
	}
	if len(found) < 100 {
		// The runtime reads a few hundred names; a handful means the walk
		// looked in the wrong place and the tests that use it prove nothing.
		t.Fatalf("found only %d LOOMCYCLE_* names; the source walk is broken", len(found))
	}
	return found
}

// Tokenising (rather than grepping) keeps names that appear only in comments
// out of the census.
var walkSourcesForEnvNames = sync.OnceValues(func() (map[string]string, error) {
	found := map[string]string{}
	walk := func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "testdata", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		switch filepath.Base(path) {
		case "env_retired.go", "env_retired_moved.go", "removed.go":
			// The tables of retired names: listing one there is not a read.
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Contains(src, []byte("LOOMCYCLE_")) {
			return nil // nothing to find, and tokenising is what costs the time
		}
		fset := token.NewFileSet()
		var s scanner.Scanner
		s.Init(fset.AddFile(path, -1, len(src)), src, nil, 0)
		for {
			_, tok, lit := s.Scan()
			if tok == token.EOF {
				return nil
			}
			if tok != token.STRING {
				continue
			}
			v, err := strconv.Unquote(lit)
			if err != nil || !envNameLiteral.MatchString(v) {
				continue
			}
			if _, ok := found[v]; !ok {
				found[v] = path
			}
		}
	}
	for _, root := range []string{"cmd", "internal"} {
		if err := filepath.WalkDir(filepath.Join("..", "..", root), walk); err != nil {
			return nil, err
		}
	}
	return found, nil
})

// TestEnvCensus_EveryReadNameIsDocumented holds the configuration guide
// (docs/CONFIGURATION.md and the pages in docs/configuration/) to the code: an environment variable the runtime reads that the configuration guide
// never names is a knob an operator cannot find.
func TestEnvCensus_EveryReadNameIsDocumented(t *testing.T) {
	repo := filepath.Join("..", "..")
	pages, err := filepath.Glob(filepath.Join(repo, "docs", "configuration", "*.md"))
	if err != nil || len(pages) == 0 {
		t.Fatalf("no configuration pages found (err %v)", err)
	}
	documented := map[string]bool{}
	nameRE := regexp.MustCompile(`LOOMCYCLE_[A-Z0-9_]*[A-Z0-9]`)
	for _, page := range append(pages, filepath.Join(repo, "docs", "CONFIGURATION.md")) {
		doc, err := os.ReadFile(page)
		if err != nil {
			t.Fatalf("read %s: %v", page, err)
		}
		for _, m := range nameRE.FindAllString(string(doc), -1) {
			documented[m] = true
		}
	}

	found := envNamesInSources(t)
	var missing []string
	for name, file := range found {
		if documented[name] {
			continue
		}
		if _, ok := envCensusExempt[name]; ok {
			continue
		}
		missing = append(missing, name+" ("+file+")")
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("%d LOOMCYCLE_* names read in code are not documented in docs/configuration/ "+
			"(add a row to environment-reference.md or the page of its feature, or an exemption with its reason):\n  %s",
			len(missing), strings.Join(missing, "\n  "))
	}

	// An exemption for a name the code no longer contains is dead weight that
	// would quietly cover a future knob of the same name.
	for name := range envCensusExempt {
		if _, ok := found[name]; !ok {
			t.Errorf("envCensusExempt lists %s, which no longer appears in the sources; remove it", name)
		}
	}
}
