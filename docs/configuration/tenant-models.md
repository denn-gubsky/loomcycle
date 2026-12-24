# Changing models without a restart

[All configuration pages](../CONFIGURATION.md)

Model aliases, tiers, user tiers, the default model and prices can be changed while the service runs, for the whole deployment or for one tenant (RFC IU). A change applies to the next run. The yaml file stays as it is.

A run's configuration is built from three layers, each written over the one before:

| Layer | Who changes it | Where it is |
|---|---|---|
| yaml | whoever edits the file, then restart or [reload](validation-and-reload.md) | `models:`, `tiers:`, `user_tiers:`, `provider_priority:`, `defaults:`, `pricing:` |
| deployment | an admin | the store |
| tenant | an admin, or the tenant's operator (`substrate:tenant`) for its own tenant | the store |

A layer holds only what it changes. Take an entry out of the layer and the layer below shows through again. A deployment that stores nothing runs exactly on its yaml. A member of a tenant cannot read or change these layers; `GET /v1/_routing` and `GET /v1/_models` show it the outcome for its own tenant, and each entry's `source` names the layer that set it.

## The document

```json
{
  "models": { "fast": { "provider": "openai", "model": "gpt-5.4-mini" } },
  "tiers": { "middle": ["fast", { "provider": "anthropic", "model": "claude-sonnet-5-5" }] },
  "user_tiers": { "free": { "tiers": { "middle": ["fast"] }, "fallback_on_error": false } },
  "provider_priority": ["openai", "anthropic"],
  "defaults": { "model": "fast" },
  "pricing": { "models": { "openai/gpt-5.4-mini": { "input": 0.7, "output": 4.2 } } },
  "hide": { "models": ["old-alias"], "tiers": [], "user_tiers": ["gold"] }
}
```

- **A tier's list is replaced whole**, and so is `provider_priority`. A user tier merges field by field, and its `tiers` by tier name.
- **A stored list runs in the order it is written.** A yaml list is still ordered by `provider_priority`. A layer that sets `provider_priority` goes back to that rule for the lists it holds and inherits. A user tier's own `provider_priority` still decides which providers of a library list its runs may use.
- **`hide` takes away an entry of a lower layer.** A run that names a hidden or unknown user tier is refused once a stored layer exists; on yaml alone an unknown one still falls back to `default`.
- **A stored alias has its meaning only when it is named alone.** Where an agent names a provider beside it, the name keeps the meaning it has in the yaml.
- **Speech and transcription.** The alias that `speech.voices` or `transcription.stt` names can point at another model: `"en-voice": {"provider": "openai", "model": "tts-1-hd", "kind": "synthesizer"}` (or `"transcriber"`). Name the kind, a model, and a provider on the `openai` driver. The alias must be one the yaml has, and it cannot be hidden. Voices, languages and limits stay as the yaml sets them, so the new model must know the voice. OCR follows the tenant's tier, or the alias `transcription.ocr.model` names. A dry run of a transcription or of OCR estimates its cost at the operator's prices.
- **Generated media.** The alias behind a [media profile](generated-media.md) can point at another model: `"img-local": {"provider": "openai", "model": "gpt-image-2", "kind": "image_generator"}` (or `"audio_generator"`). Name the kind, a model, and a provider whose driver makes what the profile makes: `gemini` or `openai` for a picture, `gemini` for a drawing or music, `openai` with a `base_url` for a sound. The alias must be one the yaml has, and it cannot be hidden.
  - The profile's `sizes`, `transparent`, `references` and limits stay as the yaml sets them, so the new model must be able to do the same. The references an agent sends go to the new provider. The yaml's `license` and the profile's `terms` are about its own model and are not repeated for another one: check the licence of the model you choose.
  - **Prices.** While `media.max_cost_per_run` or `max_cost_per_tenant_month` is in force, the model needs a price in the operator's currency, or the change is refused. For an operator's provider that is the deployment's price, whoever's key pays; for a tenant's own provider it is the tenant's (`{"per_piece": 0}` for one that costs nothing). A call is then costed as any other: the tenant's price where the tenant's key paid, else the operator's. An estimate before a call uses the operator's price, except on the tenant's own provider.
  - Calls to a tenant's own provider are held to 4 in flight per tenant.
- **An agent that names a concrete model, or has its own `models:` list, does not move.**
- **`compaction.model` of an agent does not follow.** It is a model name sent to whichever provider the run is on. Where a tenant moves such an agent to another provider, give the agent a model of that provider, or leave the field out: the run's own model then writes the summary.
- **Not changeable here yet:** the address of an operator's provider, and decision and embedding models. They stay in the yaml, as do the media profiles themselves: their names, sizes, options and limits.
- **A provider that runs agents as code (`code-js`) cannot be named**, and a tenant cannot replace, hide or reorder an entry in a way that would move an agent between a model and code.

**Keys.** A tenant's runs use the tenant's own key when it has stored one under the provider's credential name (`OPENAI_API_KEY` and so on), else the operator's. A tenant's key that the provider refuses is an error; the run does not go over to the operator's key. **Prices:** a tenant's price applies to the calls its own key paid for. A call on the operator's key is costed at the operator's price.

**When something breaks.** A tenant's entry can stop working because the operator removed what it names. A run that needs that entry is refused with the reason. The entry's `problem` says so on `GET /v1/_model_config` and `/v1/_routing`, a change of the deployment's layer lists the tenants it would break, and a yaml reload warns when it breaks the deployment's layer or tenants', and logs each entry. While the stored configuration cannot be read at all, runs are refused with 503 `model_config_unavailable` instead of going to a model the tenant did not choose.

## A tenant's own provider

A tenant can add a model service of its own, where its policy sets `own_providers: true`:

```json
{
  "providers": {
    "acme-gateway": { "driver": "openai", "base_url": "https://llm.acme.example/v1", "credential": "ACME_LLM_KEY" }
  },
  "tiers": { "middle": [{ "provider": "acme-gateway", "model": "llama-70b" }] },
  "pricing": { "models": { "acme-gateway/llama-70b": { "input": 0.2, "output": 0.6 } } }
}
```

| Field | |
|---|---|
| `driver` | `openai` (or anything compatible with it), `anthropic`, `gemini`, `deepseek`, `ollama`, `vllm`, `llamacpp` |
| `base_url` | An `https://` address without a user name, query or fragment |
| `credential` | The name of a [credential](../CREDENTIALS.md) in the **tenant's** scope. Leave it out for a service that takes no key |
| `max_context_tokens`, `header_timeout_ms`, `idle_timeout_ms` | Optional |

- **The name must not be one of the operator's providers.** If the operator later adds one of that name, the tenant's runs that use it are refused with that reason. Two tenants may use the same name for different services. A tenant can have 20.
- **Only that credential is sent, and only to that address.** Never the operator's key, and never a credential of the same name that belongs to a user or an agent. It can be stored after the provider is added; until then a run fails and says which credential is missing. A replaced key is used by the next call. Restrict the credential with `allowed_urls` to the address, as the Web UI does, so that nothing else can send it elsewhere. Do not give it a name the operator's providers look up (`OPENAI_API_KEY` and the like): those would then use it too. The Web UI stores each key you type as a new credential, so the saved provider keeps its key until you save the change; an old one can be deleted.
- **The address must be public.** Private, loopback and link-local addresses are refused each time a connection is made, whatever name leads to them, unless `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST` names the host. **An address range in that list opens every address in it to these tenants,** under any name they choose. Look at the list before you set `own_providers: true` if you filled it for your own MCP servers. A redirect is an error. These calls do not use a proxy, so they do not work on a server that reaches the internet only through one.
- **The policy's `providers` and `models` lists are about the operator's providers** and do not limit these. `operator_key: deny` does not stop them. An access rule on `use model` applies as for any provider.
- **The service reports its own token counts.** They are taken as given up to what the call can have used (the size of the request, and the agent's `max_tokens` or 256K for the answer), and count against the tenant's budgets. Cost comes from the tenant's prices, or stays empty.
- **It comes first in an inherited `provider_priority`.** Where a tier list of the operator's runs in provider order, an alias in it that you point at your provider is tried before the list's other entries. Give the tier a list of your own, or set `provider_priority`, for another order.
- **An agent that lists its own `providers:`** does not use one that is not on its list.
- **The deployment's layer cannot hold providers.** The operator's stay in the yaml (`providers:`).

## What a tenant may change

```yaml
model_config:
  tenant_policy:              # these are the defaults
    self_service: true        # a tenant operator may edit its own layer; false = admins only
    providers: ["*"]          # the operator's providers it may name, as globs; [] = none
    models: ["*"]             # the models, matched against model and provider/model
    own_providers: false      # true = it may add providers of its own
    operator_key: allow       # deny = its runs never spend the operator's keys
```

An admin can store another policy for one tenant with `PUT /v1/_model_config/policy`; a field it leaves out keeps the yaml's value. An empty list means none, and a null or an unknown key is refused. The policy limits what the tenant's own layer names, not what the operator's layers give it. `operator_key: deny` covers every run of the tenant, whichever token starts it; set in the yaml it covers the shared tenant `""` as well.

## In the Web UI

The **routing** page changes the layer. Pick a tier, a user tier, a provider or an alias on the left and change it on the right; `●` marks what this tenant changed, and **Reset** goes back to what is inherited. **Try it** sends a model one short prompt and shows its answer, time and cost.

Changes wait in the bar at the bottom until you save them. **Check** shows which agents would move to another model, and **Save** stores all of it as one revision. **History** shows earlier revisions, and what going back to one would do.

Where the policy allows it, **+** beside the providers adds one of the tenant's own: its name, type, address and key. The key is stored at once in the tenant's credentials, for that address alone; the provider itself is saved with the other changes.

An admin picks a tenant, or **Deployment** for the layer every tenant inherits, and sets what the tenant may change. Someone who may only look sees the same page without the controls.

## The API

| Request | What it does |
|---|---|
| `GET /v1/_model_config` | The layer, the effective and the inherited configuration, providers and whose key each would use, where each agent runs, the policy, and any problems |
| `PATCH /v1/_model_config` | Change the layer with a [JSON merge patch](https://www.rfc-editor.org/rfc/rfc7396): `{"base_revision": 3, "patch": {…}}`; `null` takes an entry out |
| `DELETE /v1/_model_config` | Empty the layer; `?dry_run=true` and `?base_revision=N` go in the query |
| `GET /v1/_model_config/revisions` | Its history; `?revision=N` returns one in full |
| `POST /v1/_model_config:restore` | Go back to one: `{"revision": 2}`, stored as a new revision |
| `POST /v1/_model_config:test` | Send one short prompt to `{"provider": …, "model": …}` or to an alias, `{"model": "fast"}` |
| `GET /v1/_model_config/providers/{id}/models` | The models a provider lists on the key the tenant's runs would use |
| `PUT /v1/_model_config/policy` | An admin's: `{"policy": {…}}`, or `null` to take it away |

An admin adds `?tenant=<id>` for a tenant's layer or `?scope=deployment` for the deployment's. A tenant operator needs neither.

```sh
# What would change? Nothing is stored.
curl -X PATCH "$LOOMCYCLE/v1/_model_config" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"dry_run": true, "patch": {"tiers": {"middle": ["fast"]}}}'
# Change it, from revision 0 (never set).
curl -X PATCH "$LOOMCYCLE/v1/_model_config" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"base_revision": 0, "patch": {"tiers": {"middle": ["fast"]}}}'
```

- **A dry run and a save both answer** with `moves` (the agents that go to another model, by user tier) and `warnings`: a model its provider does not list, a tier with no usable key, an agent left with no model, a schedule or webhook that names a user tier the change takes away.
- **`base_revision`** is the revision you read. If someone else saved since, the answer is 409 `revision_conflict` and nothing is stored. A save that is not a dry run must name it.
- **A refused change** answers 400 `invalid_model_config` with `problems`, one for each entry. A change is refused only for what it breaks itself, so an entry that was already broken does not block a repair elsewhere.
- **A parameter a request does not read is refused**, so a `dry_run` in the wrong place never becomes a change.
- **A test is a real, charged model call**, counted against the tenant's limits. Tests are limited to one every 10 seconds per tenant, and model lists to one per provider in the same time (429 `rate_limited`).
- **Every change is audited** before it is made (`model_config_update`, `_delete`, `_restore`, `_policy`), with the entries that changed. When the record cannot be written, the change is not made; when a recorded change is then not made, a second record says so (`…_failed`, or `…_unconfirmed` when the store did not answer). A tenant operator is told only what kind of error a provider gave; an admin sees its text, and the log has it.
- **Access rules:** reading asks `read runtime routing`; everything else asks `manage runtime routing`.

**Other clients.** The same calls are the gRPC `ModelConfig` RPC, the `modelconfig` tool of the [MCP server](../MCP_SERVER.md), and methods of both client libraries. They run the same code, so the rules, the answers and the audit are the same.

| | TypeScript | Python |
|---|---|---|
| Read | `getModelConfig` | `get_model_config` |
| Change, empty | `updateModelConfig`, `deleteModelConfig` | `update_model_config`, `delete_model_config` |
| History, undo | `listModelConfigRevisions`, `restoreModelConfig` | `list_model_config_revisions`, `restore_model_config` |
| Try a model | `testModel` | `test_model` |
| A provider's models | `listModelConfigProviderModels` | `list_model_config_provider_models` |
| An admin's policy | `setModelConfigPolicy` | `set_model_config_policy` |

```python
now = await client.get_model_config()
patch = {"tiers": {"middle": [{"provider": "openai", "model": "gpt-5.4-mini"}]}}
print((await client.update_model_config(patch, dry_run=True))["moves"])
await client.update_model_config(patch, base_revision=now["revision"])
```

With several replicas, a change is announced to the others at once, and each re-reads the store every minute in case it missed one. Snapshots carry the stored layers and policies.

**Restoring a snapshot.** A layer or policy the server already has is kept. A tenant's document that this version cannot read (one written by a newer version, say) is restored with a warning, and **that tenant's runs are refused** until the document is removed or replaced: they never go to the operator's models instead. An admin removes a layer with `DELETE /v1/_model_config` and a policy with `PUT /v1/_model_config/policy`. A document that can be read but names a provider this server lacks refuses only the runs that need it. The deployment's own layer is skipped, with a warning, when it cannot be read.
