<!--
  This file is an MD-EXPORT of the loomcycle document store — the store is the
  source of truth (/loomcycle/docs/tools). Re-export it after editing the
  store; do not hand-edit here as the primary copy.
-->
# Tools and tool policy

loomcycle exposes tools to agents through a **two-layer default-deny model**: every tool is disabled at the operator layer until env-configured, and every agent gets zero tools at the agent layer until `tools` is set in YAML. Both layers must say "yes" before a tool reaches the model.

This document explains the model end-to-end and what it means for operators wiring up new agents or new tools.

The rest of this guide is one page per topic in [`tools/`](tools/). Describe a change on the page it belongs to, not here.

## Policy

| Page | What it covers |
|---|---|
| <a id="the-two-layers"></a><a id="layer-1--operator-side-enabling-tools"></a><a id="layer-2--agent-side-exposing-tools"></a><a id="what-default-deny-means-in-practice"></a><a id="design-rationale"></a><a id="testing-the-policy"></a>[Tool policy](tools/policy.md) | The two layers, per-call access control, MCP servers, and testing a policy. |
| <a id="per-request-url-allowlist-http--webfetch--websearch"></a>[Per-request URL allowlist](tools/url-allowlist.md) | For HTTP, WebFetch and WebSearch. |
| <a id="tool-use-hooks-v07x"></a>[Tool-use hooks](tools/hooks.md) | Check, change or stop a tool call. |
| <a id="provider--tool-matrix"></a><a id="localapi-tools--openapi-gateway-scaffolded-not-the-v04-integration-vehicle"></a>[Provider × tool matrix](tools/provider-matrix.md) | Which providers support tools, and the LocalAPI gateway. |

## Tools

| Page | What it covers |
|---|---|
| <a id="built-ins"></a>[Built-in tools](tools/built-ins.md) | Every built-in tool and its switches; `Read` by line range. |
| <a id="the-agent-tool--sub-agent-spawning-v040"></a>[The `Agent` tool](tools/agent.md) | Sub-agents. |
| [The `Calc` tool](tools/calc.md) | Exact arithmetic. |
| <a id="the-channel-tool--persistent-inter-agent-message-bus-v084"></a>[The `Channel` tool](tools/channel.md) | Messages between agents. |
| <a id="context-opwait--wait-for-something-outside-loomcycle"></a><a id="context-opcapabilities--what-this-deployment-supports-v1340"></a>[The `Context` tool](tools/context.md) | `op=wait`, `op=context_items`, `op=evict` and `op=capabilities`. |
| <a id="the-decision-tool--typed-questions-for-a-decision-model"></a>[The `Decision` tool](tools/decision.md) | Typed questions for a decision model. |
| <a id="files-tools-return--the-run-inbox-and-the-file-tool"></a>[The `File` tool and the run inbox](tools/file.md) | Files that tools return, and files that outlive a run. |
| <a id="the-git-tool"></a>[The `Git` tool](tools/git.md) | Repositories. |
| [The `Identity` tool](tools/identity.md) | The tenant directory. |
| <a id="the-interruption-tool--human-in-the-loop-primitive-v0816"></a>[The `Interruption` tool](tools/interruption.md) | Ask a person. |
| <a id="the-media-tool--generated-pictures"></a>[The `Media` tool](tools/media.md) | Generated pictures and sounds. |
| <a id="the-memory-tool--persistent-agent-scoped-storage-v080"></a><a id="previous-values-and-restore-rfc-hw"></a>[The `Memory` tool](tools/memory.md) | Storage an agent keeps between runs. |
| [Vector search in Memory](tools/memory-vector-search.md) | Embedders, consolidation bands and verified writes. |
| <a id="the-skill-tool--on-demand-skills-with-a-per-agent-allowlist-rfc-ba"></a>[The `Skill` tool](tools/skill.md) | On-demand skills. |
| [The `Surface` tool](tools/surface.md) | FluidUI surfaces. |
| [The `Webhook` tool](tools/webhook.md) | Call an endpoint with a stored credential. |
| [Tools a workspace program calls](tools/workspace-app.md) | The app grant and `Llm`. |
