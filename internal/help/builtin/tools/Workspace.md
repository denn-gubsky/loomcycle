---
name: Workspace
description: "Workspace tool — open a directory on a workspace worker, run shell commands and file operations in it; it belongs to your run and is deleted when the run ends."
---
The `Workspace` tool gives you a **workspace**: a directory on a workspace
worker, a machine apart from the runtime, where you can run shell commands
(`exec`), run code in an interpreter that keeps its variables (`run_cell`),
read and change files (`read`, `write`, `edit`, `glob`, `grep`), and look at
pictures it holds (`view`) or the pages its server serves (`screenshot`).
Use it for work that needs a real shell and toolchains such as Python and
Node. For files you keep, use your volumes and the Read, Write and Edit tools.

## What you may do

Your agent's grant decides which operations work: `open` needs the grant to
open workspaces; `exec`, `run_cell`, `reset_kernel`, `start`, `stop`,
`logs`, `request` and `await` need `exec`; `write`
and `edit` need `write`; `read`, `view`, `glob`, `grep`, `list` and `status` need
`read`; `share` and `unshare` need the grant to share; `expose` and `unexpose` need the grant to expose; `screenshot` needs both `exec` and the grant to connect; `checkpoint`,
`restore` and `delete_checkpoint` need `write`, `checkpoints` needs `read`,
and `fork` needs the grant to open workspaces; `save_template` and
`delete_template` need the grant to keep templates (a tenant template also
the tenant value in your memory_scopes), and `templates` needs either that
grant or the one to open workspaces. Anything else is
refused with `not_granted`. Context op=self shows your grant.

## Lifetime

A workspace belongs to the run that opened it, by its `name`. No other run
can see or use it, not even a sub-agent you start or another run of the same
user, unless you share it with them (see Workspace/share): to them it does
not exist. It is deleted, files and all, when your run
ends; a run that is paused or waiting for input keeps it. Copy out anything
you need to keep with `read` before you finish, or `release` it early.

## Not a sandbox

Commands run on the worker's host engine, as the worker's own user, with no
isolation from the worker's machine. The environment holds only `PATH`; a
command and everything it started is killed at its timeout; output is kept
up to 1 MiB.

## The network

A workspace reaches the network only through the egress routes it was
opened with (`open`'s `egress`), each a name the operator gave an upstream:
a command calls `http://egress/<route>/<path>` and the runtime sends the
request on, adding the route's credential itself, so no secret is ever in
the workspace. A route the workspace does not hold, a method the route does
not allow, or a path that leaves the route is answered 403 with a one-line
reason.

## Operations

| op | What it does | Main arguments |
|---|---|---|
| `open` | open (or return) a workspace of this run, empty or from a template; `lifetime: durable` keeps it for your next run | `name`, `toolchain`, `egress`, `template`, `lifetime`, `channels` |
| `list` | this run's workspaces | — |
| `status` | its state, and whether its directory is on the worker | `name` |
| `release` | delete it now (a durable one is kept for your next run unless `discard`) | `name`, `discard` |
| `exec` | run a shell command in it | `name`, `command`, `cwd`, `timeout_s` |
| `run_cell` | run Python or Node code in an interpreter that keeps its variables | `name`, `code`, `kernel`, `timeout_s` |
| `reset_kernel` | stop the interpreter; the next cell starts clean | `name`, `kernel` |
| `start` | run a command that keeps running after the call (a server); returns its id | `name`, `command`, `cwd`, `port` |
| `stop` | end a server and what it started | `name`, `server` |
| `logs` | a server's latest output, or the list of servers | `name`, `server`, `tail_bytes` |
| `request` | send one HTTP request to a port your running server declared; returns status, headers, body | `name`, `port`, `method`, `path`, `headers`, `body` |
| `expose` | show the page your server serves on a port to your user, in their chat | `name`, `port`, `title`, `kind` |
| `unexpose` | withdraw that page | `name`, `port` |
| `await` | the next update your application posted from its page (what the person did), once; or `timed_out` | `name`, `timeout_s` |
| `channels` | replace the channels it declares: the messaging between you and its programs (topic `workspace-channels`) | `name`, `channels` |
| `read` | a file's text | `name`, `path`, `offset`, `limit`, `line_numbers` |
| `view` | look at a picture (PNG, JPEG, GIF, WebP) | `name`, `path` |
| `screenshot` | look at the page your running server serves on a port, in a headless browser | `name`, `port`, `path`, `width`, `height` |
| `write` | create or replace a file whole | `name`, `path`, `content` |
| `edit` | replace exact text in a file | `name`, `path`, `old_string`, `new_string`, `replace_all` |
| `glob` | find files by name | `name`, `pattern`, `path` |
| `grep` | search file contents | `name`, `pattern`, `path`, `glob`, `output_mode`, ... |
| `share` | let another run of your user read, or read and write, its files | `name`, `with`, `access` |
| `unshare` | end a share | `name`, `with` |
| `checkpoint` | record its files to come back to | `name`, `label` |
| `checkpoints` | its checkpoints, newest first | `name` |
| `restore` | put its files back to a checkpoint; stops its interpreters and commands | `name`, `checkpoint` |
| `delete_checkpoint` | remove a checkpoint and free its room | `name`, `checkpoint` |
| `fork` | open a second workspace as a copy of it, or of a checkpoint | `name`, `as`, `checkpoint` |
| `save_template` | keep a checkpoint as a template to open workspaces from | `name`, `checkpoint`, `as`, `scope` |
| `templates` | the templates you may open | — |
| `delete_template` | delete a template | `template`, `scope` |

The file operations take the same arguments as the Read, Write, Edit, Glob
and Grep tools, without `volume`, and paths are relative to the workspace.
`..`, an absolute path elsewhere and a symlink out of the workspace are
refused. An argument an operation does not take is refused.

## Checkpoints and forks

A checkpoint records a workspace's files, installed packages included, on
its worker; `restore` puts them back. Files only: an interpreter's
variables and a running command are not in it, and a restore stops them.
A checkpoint counts its full size against the workspace's disk quota, and a
workspace holds a bounded number (8 unless the operator says otherwise):
delete the ones you no longer need. `fork` opens a second workspace of your
run from the present files or a checkpoint; it is yours like any other, has
its own quota, and starts with no checkpoints and no shares. See
Workspace/checkpoint and Workspace/fork.

## Templates

A template is a starting state kept by the runtime: a checkpoint's files,
installed packages included. `save_template` keeps one, for your own runs
(`scope: user`) or every user of your tenant (`scope: tenant`); `open` with
`template` starts a new workspace as a copy of it, on any worker that has
its toolchains. See Workspace/save_template.

## A workspace shared with you

Another run of your user may share one of its workspaces with you. `list`
shows it under `shared_with_me`, named `<name>@<its agent id>`. Pass that as
`name` to `read`, `view`, `glob` and `grep`, and with a `read_write` share to `write`
and `edit`. Nothing else takes it: a share never lets you run a command,
release the workspace or share it on. In `File` it is
`workspace:<name>@<agent id>:<path>`. Your own grant still applies.

## When its worker goes away

If a workspace's worker is away too long, the workspace is marked `lost`:
its commands fail and its pages are not served. Your next turn then
carries a line from the runtime, "Workspace <name> was lost: its worker
went away, and its commands and surface fail until it is ready again.",
whether or not it showed a page. If the worker comes back with it while
your run goes on, the line is "Workspace <name> is ready again." and the
workspace answers again (a server you started may not have survived:
check with `status`). If both happened before your next turn, only the latest is
said. Your run's stream gets `workspace_lost` and `workspace_ready`.

## Errors

Every refusal is `{"error": <class>, "detail": ...}`:

- `not_granted` — your grant does not allow the operation.
- `not_found` — this run has no workspace of that name, or none of that
  name is shared with it.
- `read_only_share` — a write through a share that gives only `read`.
- `not_shared_op` — an operation a share never allows (a command, a status,
  a release, a share).
- `limit` — the run or the tenant holds as many workspaces as allowed.
- `no_worker`, `at_capacity` — no attached worker can take a new workspace.
- `worker_lost` — the worker went away during the call; whether it took
  effect is unknown, and the workspace may be gone.
- `workspaces_off` — this runtime serves no workspaces.
- `refused` — the worker will not run that command.
- `workspace_over_quota` — the write, checkpoint, restore or fork would pass
  a disk quota (checkpoints count against their workspace's).
- `checkpoint_limit`, `checkpoint_not_found` — see Workspace/checkpoint.
- `template_not_found`, `template_limit`, `template_too_large` — see
  Workspace/save_template.
