---
name: Skill/list
description: "Skill op=list — the skills you may load, each with its description and whether it is loaded now, optionally filtered by a /-glob pattern."
---
`list` shows the skills you are allowed to load, sorted by name, so you can
pick one by its description before calling `invoke`. It only shows skills your
agent's `skills:` allowlist admits.

## Arguments

- `pattern` — a `/`-glob filter. `*` matches one name segment (`doc/*`
  matches `doc/redactor`, not `doc/a/b`); `**` matches any number
  (`marketing/**`). A lone `*` matches everything. Omit it to list all.

## Returns

`{skills: [{name, description?, loaded?, loaded_chars?, unload_pending?}]}`.
A skill whose text is in your context now carries `"loaded": true` and
`loaded_chars`, the size of that text; `unload` takes it out, and
`"unload_pending": true` says an accepted unload has not replaced it yet. A
skill created at runtime may have no
description in this list; `invoke` it to read it. An empty list means no skill
you may load matches. A skill your team declares for its own agents is listed
as `./<name>`, the name `invoke` takes.

## Errors

None in practice: a pattern that matches nothing returns an empty list. A
team agent whose team cannot be read gets an error saying so, rather than a
list missing its team's skills.

## Examples

List every skill you may load:

```json
{"op": "list"}
```

```json result
{"skills": [
  {"name": "doc/redactor", "description": "Remove personal data from a document before it leaves the tenant."},
  {"name": "marketing/seo", "description": "Check a page against the SEO checklist."}]}
```

Only the skills in the `doc/` group:

```json
{"op": "list", "pattern": "doc/*"}
```
