package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// buildToolsStepOrder is the order buildTools runs its steps in. It is the
// agent-available catalog's order, and several steps read what an earlier
// one built (see the comment above buildTools).
var buildToolsStepOrder = []string{
	"http", "skills_help", "catalog_logs", "core", "memory", "channels",
	"defs", "files", "document", "history", "evaluation", "interruption",
	"introspection",
}

// buildToolsCatalog is the tool catalog buildTools leaves in b.allTools, in
// order.
var buildToolsCatalog = []string{
	"Read", "Write", "Edit", "Grep", "Glob", "NotebookEdit", "HTTP", "WebFetch",
	"WebSearch", "Skill", "Calc", "Webhook", "Memory", "Recall", "Channel",
	"AgentDef", "SkillDef", "TeamDef", "VolumeDef", "DesignSystemDef", "File", "Git",
	"Workspace", "Surface", "CredentialDef", "Crypto", "Path", "Document", "History", "Evaluation",
	"Interruption", "Context", "Identity",
}

// WHY: buildTools' step order is the catalog order agents see, and the later
// steps wire tools into ones built earlier (Document into Crypto, File and
// Memory; the TeamDef board and escalation into Document and Interruption).
// A swap of two steps compiles and passes every other test.
func TestBuildTools_StepsRunInCatalogOrder(t *testing.T) {
	// inprocess: on Linux the default would start this test binary as
	// conversion workers.
	b := &boot{cfg: &config.Config{Conversion: config.ConversionConfig{Mode: config.ConversionInProcess}}, pr: &providerResolver{}, secrets: &secretSink{}}
	var got []string
	b.toolStepHook = func(step string) { got = append(got, step) }
	b.buildTools()

	if !slices.Equal(got, buildToolsStepOrder) {
		t.Errorf("buildTools step order\n got: %s\nwant: %s", strings.Join(got, " > "), strings.Join(buildToolsStepOrder, " > "))
	}
	var names []string
	for _, tool := range b.allTools {
		names = append(names, tool.Name())
	}
	if !slices.Equal(names, buildToolsCatalog) {
		t.Errorf("tool catalog order\n got: %s\nwant: %s", strings.Join(names, " > "), strings.Join(buildToolsCatalog, " > "))
	}
	if b.teamDefTool.Board != b.documentTool || b.teamDefTool.AskHuman == nil {
		t.Errorf("TeamDef board/escalation not wired: board=%v askHuman=%v", b.teamDefTool.Board, b.teamDefTool.AskHuman != nil)
	}
	if b.cryptoTool.Docs != b.documentTool || b.calcTool.Docs != b.documentTool || b.calcTool.Memory != b.memoryTool || b.fileTool.Docs != b.documentTool || b.memoryTool.DocumentFilters != b.documentTool || b.gitTool.Crypto != b.cryptoTool {
		t.Error("Document/Crypto cross-wiring missing")
	}
}

// RFC GW §6.3 "Who may not write one": an agent. EgressRouteDef is wired on
// the operator surfaces only (wireSubstrateTools); in the agent catalog a
// model could name a route of its own and widen its way out of a workspace.
func TestBuildTools_EgressRouteDefIsNotAnAgentTool(t *testing.T) {
	b := &boot{cfg: &config.Config{Conversion: config.ConversionConfig{Mode: config.ConversionInProcess}}, pr: &providerResolver{}, secrets: &secretSink{}}
	b.buildTools()
	for _, tool := range b.allTools {
		if tool.Name() == "EgressRouteDef" {
			t.Fatal("EgressRouteDef is in the agent tool catalog; an agent could write its own egress route")
		}
	}
}

// RFC HX D3: an outbound webhook definition says where a stored credential is
// sent, so it is wired on the operator surfaces only.
func TestBuildTools_OutboundWebhookDefIsNotAnAgentTool(t *testing.T) {
	b := &boot{cfg: &config.Config{Conversion: config.ConversionConfig{Mode: config.ConversionInProcess}}, pr: &providerResolver{}, secrets: &secretSink{}}
	b.buildTools()
	for _, tool := range b.allTools {
		if tool.Name() == "OutboundWebhookDef" {
			t.Fatal("OutboundWebhookDef is in the agent tool catalog; an agent could choose where a credential is sent")
		}
	}
}

// RFC GW P15: no tool v1.172.0 removed is in the catalog. The guard reads the
// removed table, not a list of its own.
func TestBuildTools_RegistersNoRemovedTool(t *testing.T) {
	b := &boot{cfg: &config.Config{Conversion: config.ConversionConfig{Mode: config.ConversionInProcess}}, pr: &providerResolver{}, secrets: &secretSink{}}
	b.buildTools()
	for _, tool := range b.allTools {
		if r, removed := config.RemovedTool(tool.Name()); removed {
			t.Errorf("%s is in the agent tool catalog, but %s removed it", r.Name, config.RemovedIn)
		}
	}
}
