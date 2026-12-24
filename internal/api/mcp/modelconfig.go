package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// handleModelConfig serves the `modelconfig` tool: the model configuration
// changed while the service runs, delegating to the shared connector so this
// transport cannot differ from HTTP or gRPC in who may do what.
func handleModelConfig(ctx context.Context, env *handlerEnv, args json.RawMessage) (*loommcp.CallToolResult, error) {
	var req connector.ModelConfigRequest
	if len(args) > 0 {
		// Unknown arguments are refused: a misspelt dry_run would save.
		dec := json.NewDecoder(bytes.NewReader(args))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			return toolErrValidation("invalid modelconfig arguments: "+err.Error(), "Use only the arguments the tool's schema names."), nil
		}
	}
	if req.Op == "" {
		req.Op = connector.ModelConfigOpGet
	}
	res, err := env.connector.ModelConfig(ctx, req)
	if err != nil {
		var invalid *connector.ModelConfigInvalidError
		if errors.As(err, &invalid) {
			// Every refused entry, so that one more call can put them all right.
			msg := "modelconfig " + req.Op + ": " + err.Error()
			for _, p := range invalid.Problems {
				msg += "\n- " + p.Path + ": " + p.Message
			}
			return toolErrValidation(msg, "Correct the entries named and send the change again; nothing was stored."), nil
		}
		res := toolErrFrom("modelconfig "+req.Op, err)
		if info, ok := modelConfigErrInfo(connector.ModelConfigErrorCode(err)); ok {
			res.StructuredContent = loommcp.StructuredErrorJSON(info)
		}
		return res, nil
	}
	return toolResultJSON(res), nil
}

// modelConfigErrInfo says what to do about a refusal, by its code. Not in
// errclassify: "no_store" and "rate_limited" there speak of runs.
func modelConfigErrInfo(code string) (tools.ErrorInfo, bool) {
	wait := func(desc string) (tools.ErrorInfo, bool) {
		return tools.ErrorInfo{Category: tools.CategoryTransient, Retryable: true, Description: desc}, true
	}
	stop := func(c tools.ErrorCategory, desc string) (tools.ErrorInfo, bool) {
		return tools.ErrorInfo{Category: c, Description: desc}, true
	}
	switch code {
	case "bad_request":
		return stop(tools.CategoryValidation, "Correct the argument named and call again.")
	case "not_found":
		return stop(tools.CategoryValidation, "Use a revision that op=revisions lists.")
	case "revision_conflict":
		return stop(tools.CategoryBusiness, "Someone saved since you read it, and nothing was stored. Read again with op=get, check that the change still fits, and send it with the new revision.")
	case "forbidden":
		return stop(tools.CategoryPermission, "You may not make this change. Retrying will not help; an administrator of the deployment can.")
	case "no_store":
		return stop(tools.CategoryBusiness, "This deployment keeps no configuration changes. Retrying will not help.")
	case "rate_limited":
		return wait("Wait a few seconds, then call again.")
	case "provider_unavailable":
		return wait("The provider did not give its models. Call again later, or name the model yourself.")
	case "audit_unavailable":
		return wait("Nothing was changed. Call again later.")
	}
	return tools.ErrorInfo{}, false
}

// modelConfigToolDescriptor is the `modelconfig` tool.
func modelConfigToolDescriptor() loommcp.ToolDescriptor {
	return loommcp.ToolDescriptor{
		Name:        "modelconfig",
		Description: modelConfigToolDescription,
		InputSchema: rawJSON(modelConfigToolSchema),
	}
}

const modelConfigToolDescription = "Read and change which models this tenant's runs use, without a restart: model aliases, tiers, user tiers, the default model and prices. " +
	"A layer holds only what it changes over the deployment's configuration; a change applies to the next run. " +
	"op=get (default) returns the layer and its revision, the effective configuration with the layer each entry comes from (source: yaml, deployment or tenant), the providers and whose key each would use, where each agent runs, what the tenant may change, and any problems. " +
	"op=update changes the layer with patch, a JSON merge patch: {\"tiers\":{\"middle\":[\"fast\"]}} replaces that tier's list, null takes an entry out so that the inherited one shows again. Send dry_run: true first: it stores nothing and answers with the agents that would move to another model and with warnings; show them to the user, then send the same patch with base_revision set to the revision you read. " +
	"op=delete empties the layer. op=revisions lists its history (revision=N returns one in full) and op=restore goes back to revision=N. " +
	"op=test sends one short prompt to a model (provider and model, or model alone for an alias): a real, charged call, at most one every 10 seconds. op=provider_models lists what a provider serves on the key the tenant's runs would use. " +
	"op=set_policy (admin only) sets what a tenant may change. " +
	"For an admin or a tenant operator only. The tenant is your own unless you are an admin and pass another; scope=deployment is the layer under every tenant's, and an admin's. " +
	"Do NOT pass an API key: store it as a tenant credential (credentialdef) under the provider's key name, which op=get reports as key_name. " +
	"Do NOT use it to change the model of one agent (agentdef) or of one run (retune_run)."

const modelConfigToolSchema = `{
	"type": "object",
	"additionalProperties": false,
	"properties": {
		"op":            {"type": "string", "enum": ["get", "update", "delete", "revisions", "restore", "test", "provider_models", "set_policy"], "description": "get (default), update, delete, revisions, restore, test, provider_models or set_policy."},
		"scope":         {"type": "string", "enum": ["tenant", "deployment"], "description": "Whose layer: tenant (default), or deployment (admin only)."},
		"tenant":        {"type": "string", "description": "Admin only: which tenant. Naming another tenant is refused to anyone else."},
		"base_revision": {"type": "integer", "minimum": 0, "description": "update, delete, restore: the revision the change was made from; 0 for a layer never set. Required for an update that is not a dry run. If someone saved since, nothing is stored and the call fails: read again."},
		"patch":         {"type": "object", "description": "update: a JSON merge patch of the layer, with any of models {name: {provider, model}}, tiers {name: [alias or {provider, model}]}, user_tiers {name: {tiers, provider_priority, fallback_on_error, max_fallback_attempts, retry_attempts, rate_limit_cooldown_ms}}, provider_priority [provider], defaults {provider, model}, pricing {currency, models: {\"provider/model\": {input, output, ...per million tokens}}}, hide {models: [], tiers: [], user_tiers: []}, providers {name: {driver, base_url, credential}} (a tenant's own, where its policy allows them; credential names a tenant credential, never the key). A list is replaced whole."},
		"dry_run":       {"type": "boolean", "description": "update, delete, restore: answer what would change and store nothing."},
		"revision":      {"type": "integer", "minimum": 1, "description": "restore: the revision to go back to. revisions: the one to return in full."},
		"provider":      {"type": "string", "description": "test, provider_models: the provider's id."},
		"model":         {"type": "string", "description": "test: the provider's model, or an alias when provider is omitted."},
		"policy":        {"type": ["object", "null"], "description": "set_policy: any of self_service (bool), providers and models (globs the tenant may name; [] is none), operator_key (allow or deny). null takes the tenant's own policy away."}
	}
}`
