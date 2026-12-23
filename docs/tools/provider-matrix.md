# Provider × tool matrix

[Tools and tool policy](../TOOLS.md)

What works with what (Gemini added in v0.7.2 alongside the existing four backends):

|              | Anthropic | OpenAI | DeepSeek | Gemini | Ollama (tool-tuned) |
|---|:---:|:---:|:---:|:---:|:---:|
| `Read` / `Write` / `Edit`  | ✅ | ✅ | ✅ | ✅ | ✅ |
| `HTTP` / `WebFetch`        | ✅ | ✅ | ✅ | ✅ | ✅ |
| `WebSearch`                | ✅ | ✅ | ✅ | ✅ | ✅ |
| `Agent` (sub-agents)       | ✅ | ✅ | ✅ | ✅ | ✅ |
| `Skill` (on-demand)        | ✅ | ✅ | ✅ | ✅ | ✅ |
| `LocalAPI` (OpenAPI gateway) | ⏳ | ⏳ | ⏳ | ⏳ | ⏳ | (scaffolded — for future OpenAPI-without-MCP-server consumers) |
| MCP tools (stdio + HTTP)   | ✅ | ✅ | ✅ | ✅ | ✅ |
| Native cache_control       | ✅ | ❌ | ❌ | ❌ | ❌ |
| Parallel tool calls        | ✅ | ✅ | ✅ | ✅ | depends on model |
| Streaming text + tool_use  | ✅ | ✅ | ✅ | ✅ | ✅ |
| `Usage.Model` populated    | ✅ | ✅ (v0.6.0+) | ✅ | ✅ | ✅ |
| Effort hint translation    | ✅ thinking.budget_tokens | ✅ reasoning_effort | ✅ (via OpenAI wrapper) | ✅ thinkingConfig.thinkingBudget | ❌ |

Ollama caveat: tool calling only works on **tool-tuned** models (qwen3+, Llama 3.1 instruct variants, Qwen2.5-Instruct, Mistral Nemo Instruct). Non-tool-tuned models will silently drop the `tools` field instead of calling them — Ollama's behaviour, not the driver's. Tool_use IDs are synthesized by the loop because Ollama doesn't issue them.

DeepSeek caveat: the v0.6.0 driver wraps the OpenAI driver, so it inherits OpenAI's behaviour exactly. The `deepseek-reasoner` model emits `reasoning_content` separately from `content`; the driver surfaces it as `EventDone.Reasoning` (since v0.7.0) and now also as live `EventThinking` events (since v0.7.1).

Gemini caveat: enabled by `GEMINI_API_KEY` env (Google AI Studio key). Optional `GEMINI_BASE_URL` overrides for Vertex AI deployments. Gemini reads the model name from the URL path (not the request body), uses `x-goog-api-key` header auth, and emits `functionCall` parts instead of OpenAI-style `tool_calls`. The driver translates loomcycle roles (`user` / `assistant`) to Gemini's (`user` / `model`). Tool_use IDs are synthesized by the loop because Gemini doesn't issue them. Effort hint translates to `generationConfig.thinkingConfig.thinkingBudget` on gemini-2.5-flash / gemini-2.5-pro: `low` → 0 (disable), `medium` → 2048, `high` → 8192 (clamped to `max_tokens - 1024` when budget would equal/exceed `max_tokens`). Thinking *output* is opaque (Gemini emits a `thoughtSignature` blob, not text) — no `EventThinking` plumbing yet; will revisit when Gemini opens up a text-trace surface.

## LocalAPI tools — OpenAPI gateway (scaffolded; not the v0.4 integration vehicle)

Operators register a local HTTP API by pointing at an OpenAPI spec in YAML:

```yaml
local_api:
  spec: openapi.yaml          # relative to this YAML's directory
  base_url: http://localhost:3000
  tool_name_prefix: jobs       # tools become jobs__<operationId>
```

At config-load, loomcycle parses the spec and registers one tool per operation. The configured prefix determines the tool names (e.g. `jobs__listProjects`, `jobs__createApplication`). Each tool's input schema is derived from the OpenAPI parameters + request body schema. Agents call them like any other tool; loomcycle forwards the request to `base_url`.

**Status (v0.4.0).** Code, parser, dispatcher wiring, and unit tests are landed (`internal/tools/localapi/`). The runtime registers LocalAPI tools at startup when `cfg.LocalAPI.SpecPath` is non-empty. The first production consumer (jobs-search-agent) chose the MCP-server pattern instead — it runs its own `/api/mcp` Streamable-HTTP server exposing typed tools (e.g., `mcp__jobs__getAgentContext`, `mcp__jobs__patchApplication`), which loomcycle consumes through the existing MCP HTTP transport. LocalAPI stays available for future consumers that prefer "wire an OpenAPI spec, get typed tools" without standing up an MCP server.

**Why this matters when it lands.** Today an agent prompt has to spell out `GET http://localhost:3000/api/agent/context` as a string the model writes. The model occasionally invents wrong hostnames or paths (the cv-batch-adapter cv-adapter children burned all their iterations guessing hostnames in May 2026). With LocalAPI: the model sees a typed tool `jobs__getAgentContext` with parameter docs, and the URL string is loomcycle's responsibility, not the model's.

**Allowlist behaviour.** LocalAPI tools are subject to the same default-deny: agents must list them in `tools` (glob `jobs__*` works). The HTTP destination (`base_url`) is NOT subject to `LOOMCYCLE_HTTP_HOST_ALLOWLIST` — operator opting into a `local_api` entry is the explicit grant.

**No SSRF defense for `base_url`.** LocalAPI is for trusted internal APIs only. If you need allowlisted external HTTP access from agents, use the `HTTP` / `WebFetch` built-ins, which carry the full SSRF protection.

References: `internal/tools/localapi/`, `cmd/loomcycle/main.go` (registration), `loomcycle.example.yaml` (commented `local_api:` example).
