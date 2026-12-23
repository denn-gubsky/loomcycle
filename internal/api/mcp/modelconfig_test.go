package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

func TestModelConfigTool_HandsItsArgumentsToTheConnector(t *testing.T) {
	mc := &mockConnector{modelConfigRes: connector.ModelConfigResult{Scope: "tenant", Tenant: "acme", Revision: 4}}
	env := &handlerEnv{connector: mc}
	call := func(args string) *loommcp.CallToolResult {
		t.Helper()
		res, err := handleModelConfig(context.Background(), env, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := call(`{}`); res.IsError || mc.modelConfigReq.Op != "get" || !strings.Contains(res.Content[0].Text, `"revision":4`) {
		t.Errorf("default op: %+v, connector got %+v", res, mc.modelConfigReq)
	}
	call(`{"op":"update","tenant":"acme","base_revision":0,"dry_run":true,"patch":{"tiers":{"low":null}}}`)
	if got := mc.modelConfigReq; got.Op != "update" || got.Tenant != "acme" || got.BaseRevision == nil || *got.BaseRevision != 0 || !got.DryRun ||
		string(got.Patch) != `{"tiers":{"low":null}}` {
		t.Errorf("update: connector got %+v", got)
	}
	call(`{"op":"set_policy","policy":null}`)
	if got := mc.modelConfigReq; got.Op != "set_policy" {
		t.Errorf("set_policy: connector got %+v", got)
	}

	// A misspelt dry_run must not save.
	mc.modelConfigReq = connector.ModelConfigRequest{}
	if res := call(`{"op":"update","base_revision":0,"dryrun":true,"patch":{}}`); !res.IsError || mc.modelConfigReq.Op != "" {
		t.Errorf("an unknown argument reached the connector: %+v", mc.modelConfigReq)
	}

	mc.modelConfigErr = &connector.ModelConfigInvalidError{Message: "refused", Problems: []connector.ModelConfigIssue{
		{Path: "tiers.middle", Message: "one"}, {Path: "models.x", Message: "two"}}}
	if res := call(`{"op":"update","patch":{}}`); !res.IsError || !strings.Contains(res.Content[0].Text, "tiers.middle: one") || !strings.Contains(res.Content[0].Text, "models.x: two") {
		t.Errorf("a refused change does not name its entries: %+v", res)
	}
}
