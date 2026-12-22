package appgrant_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// builtinTools is every builtin tool, as a zero value. There is no global
// registry (the run tool set is built at boot), so the list is kept by hand
// and TestAppGrant_BuiltinListMatchesTheSource holds it to the source.
func builtinTools() []tools.Tool {
	return []tools.Tool{
		&builtin.A2AAgentDef{}, &builtin.A2AServerCardDef{}, &builtin.AgentTool{}, &builtin.AgentDef{},
		&builtin.Calc{}, &builtin.Channel{}, &builtin.Context{}, &builtin.CredentialDef{},
		&builtin.Crypto{}, &builtin.Decision{}, &builtin.DesignSystemDef{}, &builtin.Document{},
		&builtin.DocumentSourceDef{}, &builtin.Edit{}, &builtin.EgressRouteDef{}, &builtin.Evaluation{},
		&builtin.File{}, &builtin.FontDef{}, &builtin.Git{}, &builtin.Glob{}, &builtin.Grep{},
		&builtin.History{}, &builtin.HookDef{}, &builtin.HTTP{}, &builtin.Identity{},
		&builtin.Interruption{}, &builtin.MCPServerDef{}, &builtin.Media{}, &builtin.Memory{}, &builtin.MemoryBackendDef{},
		&builtin.NotebookEdit{}, &builtin.OperatorTokenDef{}, &builtin.OutboundWebhookDef{}, &builtin.Path{},
		&builtin.Read{}, &builtin.Recall{}, &builtin.ScheduleDef{}, &builtin.SkillDef{},
		&builtin.SkillTool{}, &builtin.Surface{}, &builtin.TeamDef{}, &builtin.VolumeDef{},
		&builtin.WebFetch{}, &builtin.Webhook{}, &builtin.WebhookDef{}, &builtin.WebSearch{},
		&builtin.Workspace{}, &builtin.Write{},
	}
}

// RFC IO §6: every builtin tool and every op of its schema is in one of the
// tables, so a tool or op added later is refused to programs until someone
// classifies it, rather than reaching them through a table that never heard
// of it. And every op a table names is one the tool still has, so a renamed
// op cannot leave a dead entry behind.
//
// What it does not catch: a new ARGUMENT that makes an op already offered
// write, remove or call a model (as overwrite or ocr do). Such an argument
// needs its own rule in Check, added by hand when the tool gains it.
func TestAppGrant_EveryRegisteredToolAndOpIsClassified(t *testing.T) {
	for _, tl := range builtinTools() {
		name := tl.Name()
		var schema struct {
			Properties struct {
				Op struct {
					Enum []string `json:"enum"`
				} `json:"op"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(tl.InputSchema(), &schema); err != nil {
			t.Fatalf("%s: schema: %v", name, err)
		}
		ops := schema.Properties.Op.Enum
		if len(ops) == 0 {
			if c := appgrant.Classify(name, ""); c == appgrant.ClassUnclassified {
				t.Errorf("%s is in none of the app tables: classify it in internal/appgrant/tables.go", name)
			}
			continue
		}
		for _, op := range ops {
			if c := appgrant.Classify(name, op); c == appgrant.ClassUnclassified {
				t.Errorf("%s op %q is in none of the app tables: classify it in internal/appgrant/tables.go", name, op)
			}
		}
		for _, op := range appgrant.TableOps(name) {
			if !slices.Contains(ops, op) {
				t.Errorf("%s: the app tables name op %q, which the tool's schema no longer has", name, op)
			}
		}
	}
}

// The hand-kept list above is every type in internal/tools/builtin with a
// Name() method, so a new builtin tool cannot be left out of the walk.
func TestAppGrant_BuiltinListMatchesTheSource(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "tools", "builtin", "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no builtin sources: %v", err)
	}
	// Any receiver form: named or not, pointer or value.
	re := regexp.MustCompile(`(?m)^func \((?:\w+ )?\*?(\w+)\) Name\(\) string`)
	var inSource []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllSubmatch(b, -1) {
			inSource = append(inSource, string(m[1]))
		}
	}
	var listed []string
	for _, tl := range builtinTools() {
		listed = append(listed, reflect.TypeOf(tl).Elem().Name())
	}
	slices.Sort(inSource)
	slices.Sort(listed)
	if !slices.Equal(inSource, listed) {
		t.Errorf("builtinTools() lists %v,\nthe source declares Name() on %v", listed, inSource)
	}
}
