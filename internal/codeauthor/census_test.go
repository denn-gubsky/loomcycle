package codeauthor

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A new place that takes a code body in, or a new field that holds one, is a
// new way to author code. This finds both by reading the source, and fails for
// one nobody has said is gated, or why it need not be. When it fails: ask the
// gate there (internal/tools/builtin/code_author.go), then list it.

// compiles matches a call that parses a body somebody hands in, or the wiring
// of one.
var compiles = regexp.MustCompile(`\bcodejs\.(Validate|ValidateSlot|CompileBody)\(|[cC]odeHook\w*\.Compile\b|\.CompileCode\(`)

// holdsCode matches a field of a definition that holds a body.
var holdsCode = regexp.MustCompile(`(json|yaml):"code_body[",]|yaml:"code"`)

type site struct {
	n   int
	why string
}

var compileSites = map[string]site{
	"internal/tools/builtin/agentdef.go": {1, "validateInlineCode, which gateNewDef and fork reach after admitCode"},
	"internal/tools/builtin/hookdef.go":  {1, "write, after admitCode"},
	"internal/codehook/runner.go":        {1, "the runner itself, called by the sites here and to run a stored hook"},
	"internal/api/http/snapshots.go":     {1, "a snapshot restore, which only the deployment's operator may do"},
	"cmd/loomcycle/boot_tools.go":        {1, "wires AgentDef.CompileCode"},
	"cmd/loomcycle/boot_substrate.go":    {1, "wires HookDef.CompileCode"},
	"cmd/loomcycle/main.go":              {1, "checks the operator's yaml agents at boot"},
}

var codeFields = map[string]site{
	"internal/tools/builtin/agentdef.go":    {1, "the stored agent definition: AgentDef and a team's own agents, gated"},
	"internal/tools/builtin/code_author.go": {2, "the gate reading the body it judges"},
	"internal/lookup/agent.go":              {1, "reads a stored definition for a run"},
	"internal/agents/sign.go":               {1, "the content hash"},
	"internal/codeauthor/stored/stored.go":  {1, "the report of what is stored"},
	"internal/config/config.go":             {1, "the operator's yaml"},
	"internal/agents/loader.go":             {1, "the operator's agent files"},
}

func TestCensus_EveryWayCodeComesInIsGatedOrListed(t *testing.T) {
	root := filepath.Join("..", "..")
	compiled, fields := map[string]int{}, map[string]int{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") || strings.HasSuffix(p, ".pb.go") {
				return err
			}
			src, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			for _, line := range strings.Split(string(src), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "//") {
					continue
				}
				if compiles.MatchString(line) {
					compiled[rel]++
				}
				if holdsCode.MatchString(line) {
					fields[rel]++
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	compare(t, "compiles a code body", compiled, compileSites)
	compare(t, "has a field holding a code body", fields, codeFields)
}

func compare(t *testing.T, what string, found map[string]int, listed map[string]site) {
	t.Helper()
	for file, n := range found {
		if listed[file].n != n {
			t.Errorf("%s %s in %d places, %d listed: gate the new one or say here why it needs no gate", file, what, n, listed[file].n)
		}
	}
	for file, s := range listed {
		if found[file] == 0 {
			t.Errorf("%s is listed (%s) but no longer %s", file, s.why, what)
		}
	}
}
