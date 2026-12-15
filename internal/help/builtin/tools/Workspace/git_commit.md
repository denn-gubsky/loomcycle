---
name: Workspace/git_commit
description: "Workspace op=git_commit — commit a git workspace's changes, signed as the runtime signs them."
---
`git_commit` makes a commit on the branch checked out. Stage files first
with `paths`, or every modified and deleted tracked file with `all`, as
`git commit -a` does; add `untracked` to `all` to stage new files too, as
`git add -A` does. The
author is the operator's (`LOOMCYCLE_GIT_AUTHOR_NAME`) or your agent's
name, never one you choose, and a `Loomcycle-Run:` line naming your run
is added to the message. When the operator sets `git.author.mode: user`
and your run acts for a person, the author is that person and the
operator's identity is the committer, with a `Loomcycle-Agent:` line
naming your agent. A commit made by git in `exec` is whatever that
session configured. You may also commit with git in `exec`. Push with
`git_push`.

## Arguments

- `name` (required) — your git workspace.
- `message` (required) — the commit message.
- `paths` — files to stage first, relative to the workspace.
- `all` — stage every modified and deleted tracked file first. New files
  are not staged.
- `untracked` — with `all`, also stage every new file, leaving out what a
  `.gitignore` (at any depth) or `.git/info/exclude` ignores. A symlink is
  committed as a link, never as what it points at. Over the repository's
  file or byte limit nothing is staged (`source_too_large`).

## Returns

`{commit}` — the new commit's id.

## Errors

- `not_granted` — committing needs the workspace write grant.
- `nothing_to_commit` — nothing is staged.
- `invalid_argument` — an empty message, a path outside the workspace, or
  `untracked` without `all`.
- `source_too_large` — `untracked` found more new files, or more bytes of
  them, than the repository's limits allow; nothing was committed.
- `unsupported_repository_feature` — as for `git_status`.
- `worker_protocol_too_old` — under `git.author.mode: user`, the worker
  holding the workspace is too old to record the person as author and the
  operator as committer apart; or `untracked` was asked of a worker too old
  to stage new files. Nothing was committed. The operator upgrades the
  worker; until then, name the new files in `paths`.

## Examples

```json
{"op": "git_commit", "name": "app", "message": "Fix the parser", "all": true}
```

```json result
{"commit": "4b825dc642cb6eb9a060e54bf8d69288fbee4904"}
```

Commit every change, new files included:

```json
{"op": "git_commit", "name": "app", "message": "Add the parser tests", "all": true, "untracked": true}
```

```json result
{"commit": "9c1f0e2d3b4a5c6d7e8f9a0b1c2d3e4f5a6b7c8d"}
```
