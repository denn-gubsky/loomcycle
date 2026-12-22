# The `Media` tool — generated pictures

[Tools and tool policy](../TOOLS.md)

`Media` makes pictures and vector drawings from a prompt with the models the operator put in the `media:` block ([CONFIGURATION.md §9r](../configuration/generated-media.md#9r-generated-media--pictures-media)). It exists only on a deployment with that block, and an agent has it only when its `tools:` lists it. It spends money or machine time, so it is never a default.

- **`op=profiles`** lists the profiles the agent may use, with their sizes, options, licence and rough cost, the limits it works under and what is left of them. It costs nothing.
- **`op=generate`** makes 1 to 4 pictures: `prompt`, a `profile` (or `makes: picture` or `makes: vector` for the default one), and optionally `aspect`, `size`, `count`, `transparent`, `references`, `seed`, `alt`, `to`, `to_model`, `dry_run`.
- **The files.** Each picture is typed by its bytes, has its metadata removed and is kept in the run's inbox under `generated/`. The answer carries references, not bytes; `to_model: true` also shows the pictures to a model that can see. The inbox goes with the run, so `to` copies a picture to a `volume` (never over an existing file) or onto a `document` chunk. The place is checked before anything is spent.
- **Vector drawings** (`makes: vector`) come back as SVG. The runtime rebuilds each from an allowlist of what draws and reports in `left_out` what it dropped. They take no `size`, `transparent` or `to_model`.
- **An existing file onto a chunk.** `Document op=set_asset` takes `from_file` (a volume or inbox reference) in place of `data`. With it an agent makes several pictures, looks at them and keeps the best one.
- **The record.** The runtime keeps what made each picture: the profile, model, prompt, seed and cost. `File op=stat` returns it, and it follows the picture onto a chunk as `generated` in `get_asset` and `get_chunk`. An agent cannot write it. Erasing a person clears the prompt and whose request it was.
- **Refusals** carry a code. Before spending: `profile_not_allowed`, `media_run_cap`, `media_month_limit`, `token_limit_exceeded`, `operator_key_restricted`. From the engine: `generation_refused` (its content rules), `generation_failed` (nothing made or counted), `generation_unknown` (no answer in time; it is counted, because it may have been billed).
- **References** (`references`) are read with the run's own rights and sent to the profile's provider. The operator sets how many a profile takes; the default is none.
- **Workspace programs** may call it with `Media/generate` in their grant, which also needs a model budget. Reading a file for it needs `Read` or a `File` op that reads contents, `to` a volume needs `File/keep`, and `to` a document needs `Document/set_asset` in that scope.
- Colours belong in the prompt as words: the tool has no palette argument, because the tried models may draw colour codes into the picture.
- The model's own guide is `Context op=help topic=Media`, with `Media/profiles` and `Media/generate`.
