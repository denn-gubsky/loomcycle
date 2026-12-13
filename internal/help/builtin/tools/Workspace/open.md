---
name: Workspace/open
description: "Workspace op=open — open a workspace for this run, or return the one of that name it already holds."
---
`open` places a new workspace on a worker that can take it and returns once
its directory exists. Opening a name your run already holds returns that
workspace unchanged.

## Arguments

- `name` (required) — your label for it in this run: 1–64 letters, digits,
  `.`, `-` or `_`, starting with a letter or digit.
- `toolchain` — a toolchain the worker must carry, e.g. `python`, `node`,
  `go`, `cpp`; `toolchains` lists the ones on offer to you. Omit it and
  `toolchains` for a general workspace, which goes on a worker with
  `python` and `node`.
- `toolchains` — a list of toolchains the worker must carry, all of them,
  e.g. `["go", "cpp", "cmake"]`. Not with `toolchain`. A toolchain only
  narrows where the workspace goes: a worker reports one only when its image
  has it, and a workspace's session cannot install a compiler.
  Your grant's `workspace.toolchains` (Context op=self shows them) are added
  to every open but a root's; with neither argument they replace the
  general workspace's `python` and `node`.
- `egress` — the routes the workspace may reach the network through, from
  those your grant names (Context op=self shows them). Omit for all of them;
  `[]` for none. A command reaches a route at `http://egress/<route>/…`;
  nothing else on the network. The routes are fixed when the workspace is
  opened: opening the same name again returns it with the routes it has.
  Each name must be a route that exists now: an operator route, or, when
  the operator turned tenant routes on, one your tenant created. A name you
  list that is no route is refused `no_route`; with `egress` omitted, the
  names of your grant that are no route are left out and named in
  `warnings`. A route added later is reached by a workspace opened after it.
- `template` — a template to start from, by name (`templates` lists them):
  your own first, then your tenant's. The workspace starts as a copy of its
  files and is then yours. Not with `toolchain` or `toolchains`: the
  template names its own.
- `lifetime` — `ephemeral` (the default: gone when your run ends) or
  `durable`: kept under your user and this name after your run ends, with
  its files. A later run of yours opens it again with
  `{"op": "open", "name": ..., "lifetime": "durable"}` and finds its files;
  it returns on the worker that holds it. Only one run holds it at a time.
  Needs your grant's `workspace.durable` and the operator's
  `workspace.durable.enabled`. An open without `lifetime` never reaches a
  durable workspace: it makes an ephemeral one. With `repo` it is a durable
  git workspace: its branch and uncommitted work are kept too. A later run
  of yours reopens or discards it only if its agent's `git_remote` allows
  fetch of the repository and the credential it was opened with resolves
  for that run; on every reopen the forge must let that credential in
  again, or it stays parked (`git_access_denied`). Repeating `repo` on a
  reopen is allowed; `credential`, `branch` and `base` must then be its own.
- `root` — a folder of your user's own machine, by the name their personal
  worker offers it under. The workspace IS that folder: the user's real
  files, not a copy, and a command runs with the user's own rights there.
  Needs your grant's `workspace.roots`, and the user's personal worker
  attached. Not with `template`, `toolchain`, `toolchains` or
  `lifetime: durable`.
  `checkpoint`, `checkpoints`, `restore`, `delete_checkpoint`, `fork`,
  `save_template` and `share` are refused on it (`not_on_root`); `release`
  leaves the folder as it is. Not offered over loomcycle's MCP server.
- `repo` — an `https` repository URL on a host the operator lists: the
  workspace is that repository checked out on its own branch (a git
  workspace; see Workspace/git_status and the git ops). Needs your
  `git_remote` fetch. Not with `template` or `root`. May be `durable`.
- `credential` — with `repo`: `$cred:<name>`, restricted to URLs covering
  the repository. Omit for a public repository. The forge must let it read
  the repository, or the open is refused (`git_access_denied`).
- `branch` — with `repo`: the workspace's own branch, the only one
  `git_push` moves. Default `loom/<name>-<id>`. Never the forge's default
  branch; one the forge already has only where the operator allows it.
- `base` — with `repo`: the full ref (`refs/heads/…`, `refs/tags/…`) or
  commit to start at. Default the forge's default branch.
- `channels` — the workspace's declared channels, the messaging between you
  and its programs (see Workspace/channels). A repeated open with
  `channels` replaces the declaration; one without leaves it. Needs your
  grant's `workspace.link` and the operator's `workspace.link`; not offered
  over loomcycle's MCP server. A workspace opened with channels is placed
  only on a worker that gives its programs the link.

## Returns

`{name, state, engine, root?, template?, egress?, warnings?, channels?}`; `state` is `ready`;
`root` names the root a workspace is on; `egress` lists the routes when it
has any; `warnings` names each route of your grant that was left out
because no route of that name exists. A git workspace also answers `repo`, `branch`, `base` (the commit
it started at) and `default_branch`.

## Errors

- `link_off` — `channels` while the operator has not turned
  `workspace.link` on.
- `not_granted` — `channels` without your grant's `workspace.link`; `egress` names a route your grant does not; or, for a
  durable workspace, your grant has no `durable`, or does not cover the
  engine or routes it was opened with.
- `no_route` — `egress` names a route that does not exist: no operator
  route has the name, and tenant routes are off or your tenant has none of
  it. The detail names it and what would make it one.
- `durable_off` — durable workspaces are off here.
- `exists` — a durable open with `repo` of a name your durable git
  workspace holds on another repository.
- `held` — another run of yours holds that durable workspace; the detail
  names its agent id. It is free when that run releases it or ends.
- `lost` — the durable workspace's worker is away: try later, or
  `release {name, discard: true}`.
- `limit` — your run (or your tenant) holds as many workspaces as allowed:
  `release` one first. For durable ones: you keep as many as allowed
  (`workspace.durable.max_per_user`); discard one first.
- `no_worker` — no attached worker serves you with those toolchains. The
  detail names the ones no worker serving you carries (or says no one worker
  carries them together) and lists those on offer. With `channels`, it may
  instead say no worker gives the link: open without `channels`, or ask the
  operator for a worker that has it.
- `no_link` — a repeated open with `channels` on a workspace whose worker
  gives its programs no link. The workspace stays open; `release` it and
  open it again with `channels`.
- `at_capacity` — every worker that could take it is full.
- `template_not_found` — no template of that name you may use.
- `workspace_over_quota` — the template holds more than a workspace may.
- `git_remote_not_allowed`, `git_network_disabled`, `host_not_allowed`,
  `acl_denied`, `credential_url_not_allowed` — a git workspace's checks.
- `git_access_denied` — the forge did not let the credential read it.
- `invalid_branch`, `branch_exists` — a `branch` the workspace may not own.
- `mirror_too_large` — the repository would take the worker's mirror past
  the operator's cap.

## Examples

A workspace for a data script:

```json
{"op": "open", "name": "analysis", "toolchain": "python"}
```

```json result
{"name": "analysis", "state": "ready", "engine": "host"}
```

A workspace that can build C++ (`toolchains` lists what is on offer):

```json
{"op": "open", "name": "build", "toolchains": ["cpp", "cmake"]}
```

```json result
{"name": "build", "state": "ready", "engine": "container"}
```
