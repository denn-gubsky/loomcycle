package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/toolchainname"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
)

// Workspace is the agent's way into workspaces (RFC GW): directories on a
// workspace worker, away from the runtime, where it runs commands and works
// on files. A workspace belongs to the run that opened it (the pin) and is
// removed when that run ends.
//
// Every op checks, in this order: the run's workspace grant, then the pin
// (the workspace is the calling run's own: anything else is "not found",
// never a hint that it exists), then the worker. The checks live here and in
// lifecycle; the worker trusts the core.
type Workspace struct {
	// Manager is nil while workspace.mode is off: every op is refused.
	Manager *lifecycle.Manager
	// ExecDefault and ExecMax are workspace.exec.default_timeout_s and
	// max_timeout_s; zero is config's default. They bound a cell too.
	ExecDefault, ExecMax time.Duration
	// KernelGrace is workspace.kernel.interrupt_grace_seconds: how long an
	// interrupted cell has to stop before its kernel is killed. Zero is
	// config's default.
	KernelGrace time.Duration
	// GitSource is the Git tool's network settings (hosts, bounds, slots,
	// the read credential resolver), shared by git workspaces (RFC GW P11).
	// Nil: no git workspace is opened.
	GitSource *GitSourceConfig
	// GitPush is workspace.push, resolved.
	GitPush config.WorkspacePushConfig
	// GitPushHosts are the hosts a git workspace may push to
	// (LOOMCYCLE_GIT_PUSH_HOSTS); empty: no push. GitPushCredential is the
	// Git tool's push resolver, whose $ghapp: tokens may write.
	GitPushHosts      []string
	GitPushCredential GitCredentialFunc
	// GitAudit records each network op of a git workspace, refused ones
	// too. Nil records nothing.
	GitAudit audit.Sink
	// GitAuthorName and GitAuthorEmail sign a git workspace's git_commit
	// (LOOMCYCLE_GIT_AUTHOR_NAME / _EMAIL); empty: the agent's name.
	GitAuthorName, GitAuthorEmail string
	// GitAuthor is the operator's git.author policy (RFC ID part A), the
	// Git tool's: in mode user git_commit names the person as author and
	// GitAuthorName / GitAuthorEmail as committer. Nil commits as before.
	GitAuthor *GitAuthor
	// Link is workspace.link, resolved (RFC HL P2): whether a workspace may
	// declare channels, and how many. Off unless enabled.
	Link config.WorkspaceLinkConfig
}

func (w *Workspace) Name() string { return "Workspace" }

func (w *Workspace) Description() string {
	return "Open a workspace — a directory on a workspace worker, away from the runtime — and run shell commands and file operations in it. " +
		"Pick the operation with `op`: open (`name`, optional `toolchain` or `toolchains`: what the worker must carry, default python and node; optional `egress`: the routes it may reach the network through, default all your grant names (one that is no route is refused no_route when named, and left out and named in `warnings` when not); with `repo`, an https repository URL, a git workspace: the repository checked out on its own branch, optional `branch` (default loom/<name>-<id>), `base` (a full ref or commit to start at, default the forge's default branch) and `credential` ($cred:<name>), which needs your git_remote fetch), list (your run's workspaces, and with workspace.durable also `parked`: your user's durable workspaces this run does not hold, to open again by name; `held` when another run of yours has one), status, release; toolchains lists the toolchains a workspace you open may ask for, each with the engines it is on; exec (`command`, optional `cwd`, `timeout_s`); " +
		"read, write, edit, glob, grep with the same arguments as the Read, Write, Edit, Glob and Grep tools (no `volume`); " +
		"run_cell (`code`, optional `kernel` python|node, `timeout_s`) runs code in an interpreter that keeps its variables between cells, reset_kernel starts it clean. " +
		"view (`path`) shows you a PNG, JPEG, GIF or WebP from the workspace as a picture, e.g. a chart you drew. " +
		"start (`command`, optional `cwd`, `port`) runs a command that keeps running after the call, a server, and returns its id; stop (`server`) ends it; logs (`server`) reads its latest output, or without server lists the servers; request (`port`, `method`, `path`, optional `headers`, `body`) sends one HTTP request to a port a running server of the workspace declared and returns its status, headers and body (cut at 1 MiB); screenshot (`port`, optional `path`, `width`, `height`) loads that port's page (default /) in a headless browser in the workspace and shows you the picture, on a worker whose sessions carry the browser; expose (`port`, optional `title`, `kind` page|panel, `idle_timeout_s`) publishes that port to your user as a page in their chat and returns its base_path, unexpose (`port`) withdraws it; await (optional `timeout_s`) returns the next update your application posted to the address its servers find in LOOMCYCLE_UPDATE_URL (what the person did in the page), or timed_out. " +
		"With your workspace.link grant, open's `channels` declares the workspace's channels, the messaging between you and its programs (name to {from: app|agent, wake?, listen?, bounds, schema?}); channels (`name`, `channels`) replaces that declaration, dropping the channels it no longer names with their messages; status shows it. " +
		"git_status, git_diff (optional `path`, `staged`, `rev`), git_log (optional `rev`, `max`) read a git workspace's repository; git_commit (`message`, optional `paths`, `all`, `untracked` with all for new files), git_branch (optional `create`, `from`; without create lists them) and git_checkout (`branch`, or `rev` detached) change it; or use git in exec. " +
		"git_fetch (`name`) brings a git workspace's forge branches in as origin/*; git_pull also fast-forwards the current branch to its origin/ twin (when it has diverged, merge or rebase with exec); git_push (optional `force`) pushes your own branch, and only it, to the forge (needs your git_remote push). " +
		"share (`name`, `with`: another run of your user by its agent id, `access`: read or read_write, optional `connect`: also its exposed pages) and unshare (`name`, `with`). " +
		"checkpoint (`name`, optional `label`) records the workspace's files and answers an id; checkpoints lists them; restore (`name`, `checkpoint`) puts the files back and stops its interpreters and commands; delete_checkpoint frees one; fork (`name`, `as`, optional `checkpoint`) opens a second workspace of yours as a copy. Checkpoints count against the workspace's disk quota. " +
		"A workspace another agent shared with you is named `<name>@<its agent id>` (list shows them): read, view, glob and grep on it, write and edit with read_write, and request to a port its owner exposed when shared with connect; never exec or run_cell. " +
		"A workspace belongs to the run that opened it and is deleted when that run ends; copy out what you need to keep with read. " +
		"Commands run on the worker's host engine as the worker's user with no isolation: it is not a sandbox, and has no network guarantees either way. " +
		"Use this for work that needs a real shell and toolchains (python and node, and whatever else toolchains lists); use Read/Write/Edit on your volumes for files you keep. " +
		"Paths are relative to the workspace; `..`, absolute paths elsewhere and symlinks out of it are refused. See the `Workspace` help topic."
}

func (w *Workspace) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"op":               {"type": "string", "enum": ["open","release","list","status","toolchains","exec","read","write","edit","glob","grep","share","unshare","run_cell","reset_kernel","view","start","stop","logs","request","await","channels","expose","unexpose","screenshot","checkpoint","checkpoints","restore","delete_checkpoint","fork","save_template","delete_template","templates","git_fetch","git_pull","git_push","git_status","git_diff","git_log","git_commit","git_branch","git_checkout"]},
			"name":             {"type": "string", "description": "The workspace's name, your label for it within this run: 1-64 letters, digits, '.', '-', '_'. Every op but list takes it. A workspace shared with you: <name>@<owner agent id> (read, write, edit, glob, grep only)."},
			"with":             {"type": "string", "description": "share/unshare: the agent id of the run to share with: your parent, a child, a sibling or another run of your user."},
			"access":           {"type": "string", "enum": ["read","read_write"], "description": "share: read (read, glob, grep and copying files out) or read_write (also writing files in). Never commands."},
			"lifetime":         {"type": "string", "enum": ["ephemeral","durable"], "description": "open: ephemeral (default, gone when your run ends) or durable (kept under your user and this name for your next run; needs workspace.durable; list's parked names your user's). With repo, a durable git workspace: a later run reopens it only if its git_remote covers the repository and the recorded credential resolves, and the forge lets it in again."},
			"root":             {"type": "string", "description": "open: a folder of your user's own machine, by the name their personal worker offers it under; the workspace IS that folder, the user's real files (needs workspace.roots; not with template, toolchain or lifetime durable). Checkpoints, fork, templates and shares are refused on it, and release leaves the folder."},
			"channels":         {"type": "object", "description": "open, channels: the workspace's declared channels, the messaging between you and the programs you run in it: channel name (1-32 of a-z 0-9 _ -) to {from: app|agent, wake?, listen?, max_messages?, ttl_s?, max_per_minute?, max_bytes?, schema?}. Replaces the declaration; {} declares none. Needs workspace.link."},
			"discard":          {"type": "boolean", "description": "release: delete a durable workspace, files and all, instead of keeping it (default false)."},
			"connect":          {"type": "boolean", "description": "share: also let the peer send requests to the ports you exposed (needs your workspace.connect grant; default false)."},
			"toolchain":        {"type": "string", "description": "open: a toolchain the worker must carry, e.g. python, node, go, cpp (op toolchains lists those on offer). Omit it and toolchains for a general workspace, on a worker with python and node."},
			"toolchains":       {"type": "array", "items": {"type": "string"}, "description": "open: the toolchains the worker must carry, all of them, e.g. [go, cpp, cmake]; not with toolchain."},
			"egress":           {"type": "array", "items": {"type": "string"}, "description": "open: the egress routes the workspace may send requests out through, at http://egress/<route>/…, from those your grant names. Omit for all of them; [] for none."},
			"command":          {"type": "string", "description": "exec, start: a shell command line, run with /bin/sh -c."},
			"cwd":              {"type": "string", "description": "exec, start: the directory to start in, relative to the workspace (default its root)."},
			"port":             {"type": "integer", "minimum": 1, "maximum": 65535, "description": "start: the port the server listens on, recorded with it; request: the port to send to, one a running server of this workspace declared at start (through a share: one its owner exposed); expose, unexpose: the port to publish to your user or withdraw; screenshot: the port of a running server of this workspace whose page to take a picture of."},
			"method":           {"type": "string", "description": "request: the HTTP method, upper case (GET, POST, ...)."},
			"headers":          {"type": "object", "additionalProperties": {"type": "string"}, "description": "request: headers to send, name to value. Content-Length, Transfer-Encoding and Connection are the runtime's."},
			"body":             {"type": "string", "description": "request: the body to send, up to 1 MiB."},
			"title":            {"type": "string", "description": "expose: the page's title, shown to the user (one line, up to 200 bytes)."},
			"kind":             {"type": "string", "enum": ["page","panel"], "description": "expose: how the chat shows it (default page)."},
			"idle_timeout_s":   {"type": "integer", "minimum": 60, "description": "expose: close the page after this many seconds no one used it, for a page the user keeps open (a dashboard). Default and ceiling are the operator's."},
			"width":            {"type": "integer", "minimum": 1, "maximum": 1920, "description": "screenshot: the browser's viewport width in pixels (default 1280)."},
			"height":           {"type": "integer", "minimum": 1, "maximum": 1080, "description": "screenshot: the browser's viewport height in pixels (default 800)."},
			"server":           {"type": "string", "description": "stop, logs: the server's id, as start returned it (srv-1, ...)."},
			"tail_bytes":       {"type": "integer", "minimum": 1, "description": "logs with server: how much of its latest output to return (default 65536, at most 262144)."},
			"timeout_s":        {"type": "integer", "minimum": 1, "description": "exec: seconds before the command and everything it started are killed; run_cell: seconds before the cell is interrupted; await: seconds to wait for an update. Default and ceiling are the operator's."},
			"code":             {"type": "string", "description": "run_cell: the code to run, up to 1 MiB. The last expression's value is returned."},
			"kernel":           {"type": "string", "enum": ["python","node"], "description": "run_cell, reset_kernel: the interpreter (default python)."},
			"label":            {"type": "string", "description": "checkpoint: a note to tell it by, up to 200 characters."},
			"checkpoint":       {"type": "string", "description": "restore, delete_checkpoint: the checkpoint's id (checkpoints lists them); fork: the checkpoint to start from (default the present files); save_template: the checkpoint to save."},
			"as":               {"type": "string", "description": "fork: the new workspace's name; save_template: the template's name."},
			"template":         {"type": "string", "description": "open: a template to start the workspace from, by name (templates lists them; your own first, then your tenant's); delete_template: the template to delete."},
			"repo":             {"type": "string", "description": "open: an https repository URL on a host the operator lists; the workspace is that repository checked out (a git workspace)."},
			"branch":           {"type": "string", "description": "open with repo: the workspace's own branch, the only one a push may move; never the forge's default branch, and one the forge already has only when the operator allows it. Default loom/<name>-<id>. git_checkout: the branch to check out. fork of a git workspace: the fork's own branch (default loom/<as>-<id>; a named one only where the operator allows adopting existing branches)."},
			"base":             {"type": "string", "description": "open with repo: the full ref (refs/heads/..., refs/tags/...) or commit to start at. Default the forge's default branch."},
			"credential":       {"type": "string", "description": "open with repo: the credential to fetch with, $cred:<name>, restricted to URLs covering the repository. Omit for a public repository."},
			"all_users":        {"type": "boolean", "description": "templates: every user's templates of your tenant too (a tenant operator's session only)."},
			"owner":            {"type": "string", "description": "delete_template with scope user: the user whose template to delete (a tenant operator's session only; default yourself)."},
			"scope":            {"type": "string", "enum": ["user","tenant"], "description": "save_template, delete_template: user (your runs only) or tenant (every user of your tenant; needs the tenant value in memory_scopes)."},
			"path":             {"type": "string", "description": "read/write/edit: the file; glob/grep: the directory to search. Relative to the workspace. request: the request target, starting with / (e.g. /api/items?page=2); screenshot: the page to load, starting with / (default /)."},
			"content":          {"type": "string", "description": "write: the whole new file, up to 1 MiB."},
			"old_string":       {"type": "string", "description": "edit: the exact text to replace; unique unless replace_all."},
			"new_string":       {"type": "string", "description": "edit: the replacement."},
			"replace_all":      {"type": "boolean", "description": "edit: replace every occurrence."},
			"force":            {"type": "boolean", "description": "git_push: let the push rewrite your own branch on the forge (default false: a push that is no fast-forward is refused)."},
			"staged":           {"type": "boolean", "description": "git_diff: diff the index against HEAD instead of the files against the index."},
			"rev":              {"type": "string", "description": "git_diff: diff against this commit; git_log: start here (default HEAD); git_checkout: check out this commit, detached, instead of a branch."},
			"max":              {"type": "integer", "minimum": 1, "description": "git_log: at most this many commits (default 50, at most 200)."},
			"message":          {"type": "string", "description": "git_commit: the commit message. A line naming your run is added."},
			"paths":            {"type": "array", "items": {"type": "string"}, "description": "git_commit: files to stage before committing, relative to the workspace."},
			"all":              {"type": "boolean", "description": "git_commit: stage every modified and deleted tracked file first."},
			"untracked":        {"type": "boolean", "description": "git_commit, with all: also stage new files, leaving out what .gitignore or .git/info/exclude ignores."},
			"create":           {"type": "string", "description": "git_branch: a branch to create (needs write); omit to list them."},
			"from":             {"type": "string", "description": "git_branch with create: where the new branch starts (default HEAD)."},
			"offset":           {"type": "integer", "minimum": 1, "description": "read: first line, from 1. Turns on line mode."},
			"limit":            {"type": "integer", "minimum": 1, "description": "read: how many lines. Turns on line mode."},
			"line_numbers":     {"type": "boolean", "description": "read: prefix each line with its number. Turns on line mode."},
			"pattern":          {"type": "string", "description": "glob: a glob (*, ?, [..], **); grep: an RE2 regular expression."},
			"glob":             {"type": "string", "description": "grep: only files whose name matches this one-segment pattern."},
			"output_mode":      {"type": "string", "enum": ["files_with_matches","content","count"], "description": "grep: what to return (default files_with_matches)."},
			"case_insensitive": {"type": "boolean", "description": "grep: match without regard to case."},
			"multiline":        {"type": "boolean", "description": "grep: . matches newlines, ^ and $ match at line boundaries."},
			"head_limit":       {"type": "integer", "description": "grep: at most this many results (default 100)."},
			"-A":               {"type": "integer", "description": "grep content: lines after each match, at most 1000."},
			"-B":               {"type": "integer", "description": "grep content: lines before each match, at most 1000."},
			"-C":               {"type": "integer", "description": "grep content: lines before and after each match, at most 1000."}
		},
		"required": ["op"]
	}`)
}

// workspaceOpArgs are the arguments each op takes besides op. An argument
// another op takes is refused, as a misspelt one is: silently dropping it
// would do something the caller did not ask for.
var workspaceOpArgs = map[string][]string{
	"open":         {"name", "toolchain", "toolchains", "egress", "template", "lifetime", "root", "repo", "branch", "base", "credential", "channels"},
	"release":      {"name", "discard"},
	"list":         {},
	"status":       {"name"},
	"exec":         {"name", "command", "cwd", "timeout_s"},
	"read":         {"name", "path", "offset", "limit", "line_numbers"},
	"write":        {"name", "path", "content"},
	"edit":         {"name", "path", "old_string", "new_string", "replace_all"},
	"glob":         {"name", "pattern", "path"},
	"grep":         {"name", "pattern", "path", "glob", "output_mode", "case_insensitive", "multiline", "head_limit", "-A", "-B", "-C"},
	"run_cell":     {"name", "code", "kernel", "timeout_s"},
	"reset_kernel": {"name", "kernel"},
	// RFC GW §5.4: checkpoints of the run's own workspace, and a fork of it.
	"checkpoint":        {"name", "label"},
	"checkpoints":       {"name"},
	"restore":           {"name", "checkpoint"},
	"delete_checkpoint": {"name", "checkpoint"},
	"fork":              {"name", "as", "checkpoint", "branch"},
	// RFC GW §5.5: a checkpoint of the run's own workspace saved as a
	// template, a template deleted, and the templates the run may open.
	"save_template":   {"name", "checkpoint", "as", "scope"},
	"delete_template": {"template", "scope", "owner"},
	"templates":       {"all_users"},
	"view":            {"name", "path"},
	"start":           {"name", "command", "cwd", "port"},
	"stop":            {"name", "server"},
	"logs":            {"name", "server", "tail_bytes"},
	// RFC GW §5.3, D26: one HTTP request to a port of a server of the
	// run's own workspace (P9 plan §3.2).
	"request": {"name", "port", "method", "path", "headers", "body"},
	// RFC GW §5.3: the next update the workspace's application posted.
	"await": {"name", "timeout_s"},
	// RFC HL §2: replace the declaration of the run's own workspace.
	"channels": {"name", "channels"},
	// RFC GW §5.3: publish a port to the run's user, and withdraw it.
	"expose":   {"name", "port", "title", "kind", "idle_timeout_s"},
	"unexpose": {"name", "port"},
	"share":    {"name", "with", "access", "connect"},
	"unshare":  {"name", "with"},
	// RFC GW §5.8: a picture of a page a server of the run's own workspace
	// serves, by a browser in its container session (P10 plan §10).
	"screenshot": {"name", "port", "path", "width", "height"},
	// RFC GW P11: a git workspace's network ops.
	"git_fetch": {"name"},
	"git_pull":  {"name"},
	"git_push":  {"name", "force"},
	// RFC GW P11: its local ops.
	"git_status":   {"name"},
	"git_diff":     {"name", "path", "staged", "rev"},
	"git_log":      {"name", "rev", "max"},
	"git_commit":   {"name", "message", "paths", "all", "untracked"},
	"git_branch":   {"name", "create", "from"},
	"git_checkout": {"name", "branch", "rev"},
	// RFC HH §3: the toolchains a workspace the run opens may ask for.
	"toolchains": {},
}

// WorkspaceMCPOps are the ops the Workspace tool takes over loomcycle's MCP
// server, where the owner is the session's principal (RFC GW D35, P9 plan
// §3.5): the lifecycle, commands and the file ops. Sharing, interpreters and
// servers are a run's.
var WorkspaceMCPOps = []string{"open", "release", "list", "status", "exec", "read", "write", "edit", "glob", "grep",
	// RFC GW P6, D-P6-24 (ruled 2026-11-25): templates, as the principal;
	// and the checkpoints a template is saved from (D-P6-14: they act on the
	// pinned row and need nothing of its owner).
	"checkpoint", "checkpoints", "delete_checkpoint", "save_template", "templates", "delete_template"}

var workspaceMCPOps = func() map[string]bool {
	m := map[string]bool{}
	for _, op := range WorkspaceMCPOps {
		m[op] = true
	}
	return m
}()

// workspaceSharedOps are the ops that take a workspace shared with the run
// (<name>@<agent id>): reading and, through a read_write share, writing
// files. Never a command, a status, a release or a share of it (RFC GW D20).
//
// view is a read (RFC GW §5.8: grant read): a read share allows it.
var workspaceSharedOps = map[string]bool{"read": true, "glob": true, "grep": true, "write": true, "edit": true, "view": true,
	// A git workspace's reads (RFC GW P11 plan §3.7): status, diff and log.
	"git_status": true, "git_diff": true, "git_log": true}

// workspaceOpGrant is the grant each op needs: an operation of the run's
// workspace.ops, "open" for workspace.open, or "any" for any grant at all
// (release: only an owner reaches a workspace to release, and an owner was
// granted open).
var workspaceOpGrant = map[string]string{
	"open": "open", "release": "any",
	// What an open may ask for is open's to know (RFC HH §3).
	"toolchains": "open", "list": config.WorkspaceOpRead, "status": config.WorkspaceOpRead,
	"exec": config.WorkspaceOpExec, "read": config.WorkspaceOpRead, "glob": config.WorkspaceOpRead, "grep": config.WorkspaceOpRead,
	"view":  config.WorkspaceOpRead,
	"write": config.WorkspaceOpWrite, "edit": config.WorkspaceOpWrite,
	// A cell runs code as a command does (RFC GW §5.7: grants exec).
	"run_cell": config.WorkspaceOpExec, "reset_kernel": config.WorkspaceOpExec,
	// A server is a command that keeps running (RFC GW §7: exec covers
	// servers); its output is a command's, so reading it is exec's too.
	"start": config.WorkspaceOpExec, "stop": config.WorkspaceOpExec, "logs": config.WorkspaceOpExec,
	// What a server's application posted is a server's output (exec).
	"await": config.WorkspaceOpExec,
	// A request reaches what a command in the workspace could reach (curl to
	// the same port), so it is exec's for the owner (P9 plan D-P9-20); a
	// request through a share is connect's instead (see Execute).
	"request": config.WorkspaceOpExec,
	// expose puts model-written active content in front of a person: its
	// own grant (RFC GW §7). Withdrawing it needs the same.
	"expose": "expose", "unexpose": "expose",
	// Declaring channels needs workspace.link (RFC HL §7, B17); so does open
	// with channels, checked beside open's own grant.
	"channels": "link",
	// A screenshot loads a server's page (RFC GW §5.8: grant connect), and
	// the page's scripts run in the session, reaching what a command there
	// reaches, as the owner's request does (exec, D-P9-20): so both, never
	// connect alone (P10 review, MEDIUM; narrows §5.8).
	"screenshot": "connect_and_exec",
	// share needs the share grant and what it hands over: checked in share.
	"share": "share", "unshare": "share",
	// A checkpoint and a restore change what the workspace holds; a fork
	// opens a workspace (RFC GW §5.4).
	"checkpoint": config.WorkspaceOpWrite, "restore": config.WorkspaceOpWrite, "delete_checkpoint": config.WorkspaceOpWrite,
	"checkpoints": config.WorkspaceOpRead, "fork": "open",
	// Saving and deleting a template need workspace.templates (RFC GW
	// §5.5); listing them, the grant to open one or to save one.
	"save_template": "templates", "delete_template": "templates", "templates": "open_or_templates",
	// A git workspace's network ops (RFC GW P11 plan §3.7): a fetch and a
	// pull change what it holds; a push changes nothing in it, and needs
	// git_remote push besides (checked in gitNetOp).
	"git_fetch": config.WorkspaceOpWrite, "git_pull": config.WorkspaceOpWrite, "git_push": config.WorkspaceOpRead,
	// Its local ops: reading the repository is read; changing it is write
	// (git_branch creating one is checked in gitLocal).
	"git_status": config.WorkspaceOpRead, "git_diff": config.WorkspaceOpRead, "git_log": config.WorkspaceOpRead,
	"git_branch": config.WorkspaceOpRead, "git_commit": config.WorkspaceOpWrite, "git_checkout": config.WorkspaceOpWrite,
}

type workspaceInput struct {
	Op        string `json:"op"`
	Name      string `json:"name"`
	Toolchain string `json:"toolchain"`
	// Toolchains is open's list, all required (RFC HH §3): nil when absent.
	Toolchains *[]string `json:"toolchains"`
	// Lifetime is open's: "" or ephemeral, or durable (RFC GW §4.2, P12).
	Lifetime string `json:"lifetime"`
	// Root is open's: a folder of the user's own machine their personal
	// worker offers, by name (RFC GW §4.5, P13).
	Root string `json:"root"`
	// Discard is release's: remove a durable workspace instead of parking it.
	Discard         bool   `json:"discard"`
	Command         string `json:"command"`
	Cwd             string `json:"cwd"`
	TimeoutS        int    `json:"timeout_s"`
	Path            string `json:"path"`
	Content         string `json:"content"`
	OldString       string `json:"old_string"`
	NewString       string `json:"new_string"`
	ReplaceAll      bool   `json:"replace_all"`
	Offset          *int   `json:"offset"`
	Limit           *int   `json:"limit"`
	LineNumbers     bool   `json:"line_numbers"`
	Pattern         string `json:"pattern"`
	Glob            string `json:"glob"`
	OutputMode      string `json:"output_mode"`
	CaseInsensitive bool   `json:"case_insensitive"`
	Multiline       bool   `json:"multiline"`
	HeadLimit       int    `json:"head_limit"`
	After           int    `json:"-A"`
	Before          int    `json:"-B"`
	Context         int    `json:"-C"`
	Code            string `json:"code"`
	Kernel          string `json:"kernel"`
	With            string `json:"with"`
	Access          string `json:"access"`
	Connect         *bool  `json:"connect"`
	// Egress is open's routes: nil when absent (the whole grant), empty
	// for none.
	Egress     *[]string         `json:"egress"`
	Label      string            `json:"label"`
	Checkpoint string            `json:"checkpoint"`
	As         string            `json:"as"`
	Template   string            `json:"template"`
	Repo       string            `json:"repo"`
	Branch     string            `json:"branch"`
	Base       string            `json:"base"`
	Credential string            `json:"credential"`
	Force      bool              `json:"force"`
	Staged     bool              `json:"staged"`
	Rev        string            `json:"rev"`
	Max        int               `json:"max"`
	Message    string            `json:"message"`
	Paths      []string          `json:"paths"`
	All        bool              `json:"all"`
	Untracked  bool              `json:"untracked"`
	Create     string            `json:"create"`
	From       string            `json:"from"`
	AllUsers   bool              `json:"all_users"`
	Owner      string            `json:"owner"`
	Scope      string            `json:"scope"`
	Port       int               `json:"port"`
	Server     string            `json:"server"`
	TailBytes  int               `json:"tail_bytes"`
	Method     string            `json:"method"`
	Headers    map[string]string `json:"headers"`
	Body       string            `json:"body"`
	Title      string            `json:"title"`
	Kind       string            `json:"kind"`
	// IdleTimeoutS is expose's page idle timeout (RFC HI §3); zero is the
	// operator's.
	IdleTimeoutS int `json:"idle_timeout_s"`
	// Width and Height are screenshot's viewport; zero is the default.
	Width  int `json:"width"`
	Height int `json:"height"`
	// Channels is open's and op=channels's declaration (RFC HL §2), parsed
	// by workspacelink.ParseDeclaration: empty when absent (open keeps the
	// declaration), and the literal null or {} declares none.
	Channels json.RawMessage `json:"channels"`
}

// workspaceRefusal is a failure the model sees: a class and a detail.
func workspaceRefusal(class, detail string) tools.Result {
	out := map[string]string{"error": class}
	if detail != "" {
		out["detail"] = detail
	}
	b, _ := json.Marshal(out)
	return tools.Result{Text: string(b), IsError: true}
}

// refusalParts reads back the class and detail of a workspaceRefusal.
func refusalParts(res tools.Result) (class, detail string) {
	var r struct {
		Error  string `json:"error"`
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal([]byte(res.Text), &r)
	return r.Error, r.Detail
}

func workspaceOK(v any) tools.Result {
	b, err := json.Marshal(v)
	if err != nil {
		return workspaceRefusal("failed", "could not encode the result")
	}
	return tools.Result{Text: string(b)}
}

func (w *Workspace) Execute(ctx context.Context, input json.RawMessage) (tools.Result, error) {
	in, res, ok := decodeWorkspaceInput(input)
	if !ok {
		return res, nil
	}
	if !gitNetworkCall(in) {
		if !durableCall(in) {
			return w.execute(ctx, in)
		}
		// A durable open or discard is a git workspace's takeover only
		// when the name turns out to be one: its line is written when its
		// checks ran (they name the host first), refused or not.
		ev := w.gitAuditEvent(ctx, in)
		res, err := w.execute(withGitAudit(ctx, &ev), in)
		if ev.GitHost != "" {
			w.recordGit(ev, res)
		}
		return res, err
	}
	// Every network op of a git workspace writes one audit line, a refused
	// one too (RFC GW P11 plan §3.7).
	ev := w.gitAuditEvent(ctx, in)
	res, err := w.execute(withGitAudit(ctx, &ev), in)
	w.recordGit(ev, res)
	return res, err
}

// workspaceGrantHolds reports whether pol holds need, a workspaceOpGrant value.
func workspaceGrantHolds(pol tools.WorkspacePolicyValue, need string) bool {
	switch need {
	case "open":
		return pol.Open
	case "any":
		return pol.Grants()
	case "share":
		return pol.Share
	case "expose":
		return pol.Expose
	case "connect":
		return pol.Connect
	case "connect_and_exec":
		return pol.Connect && pol.Allows(config.WorkspaceOpExec)
	case "templates":
		return pol.Templates
	case "open_or_templates":
		return pol.Open || pol.Templates
	case "link":
		return pol.Link
	default:
		return pol.Allows(need)
	}
}

func (w *Workspace) execute(ctx context.Context, in workspaceInput) (tools.Result, error) {
	declares := in.Op == "channels" || len(in.Channels) > 0
	// Over the MCP server a workspace declares no channels (RFC HL P2,
	// ruling 3): said before the grant, which a session never holds, so the
	// refusal names the reason.
	if _, mcp := lifecycle.PrincipalOwnerFrom(ctx); declares && mcp && tools.RunID(ctx) == "" {
		return workspaceRefusal("not_over_mcp", "channels are declared inside a run; over the MCP server a workspace has none"), nil
	}
	// 1. The grant.
	pol := tools.PolicyOf(ctx).Workspace
	declared := tools.PolicyOf(ctx).Declared.Workspace // what its own definition grants, for a refusal
	need := workspaceOpGrant[in.Op]
	if _, _, shared := lifecycle.SplitShared(in.Name); shared && in.Op == "request" {
		// A peer's request reaches only exposed ports, never a command's
		// reach: its own connect grant, not exec (RFC GW D20, §7).
		need = "connect"
	}
	if !workspaceGrantHolds(pol, need) {
		return workspaceRefusal("not_granted", fmt.Sprintf("this agent's workspace grant does not allow %s", in.Op)+
			tools.NarrowedByStarter(workspaceGrantHolds(declared, need))), nil
	}
	if declares {
		if !pol.Link {
			return workspaceRefusal("not_granted", "this agent's workspace grant does not allow declaring channels (workspace.link)"+tools.NarrowedByStarter(declared.Link)), nil
		}
		if !w.Link.Enabled {
			return workspaceRefusal("link_off", "this runtime does not let workspaces declare channels (workspace.link.enabled is off)"), nil
		}
	}
	switch in.Lifetime {
	case "", store.WorkspaceLifetimeEphemeral:
	case store.WorkspaceLifetimeDurable:
		// A durable workspace outlives the run: its own grant (RFC GW P12
		// ruling Q1), beside open.
		if !pol.Durable {
			return workspaceRefusal("not_granted", "this agent's workspace grant does not allow durable workspaces (workspace.durable)"+tools.NarrowedByStarter(declared.Durable)), nil
		}
	default:
		return workspaceRefusal("invalid_argument", fmt.Sprintf("lifetime %q: want ephemeral or durable", in.Lifetime)), nil
	}
	// A root is the user's real folder: its own grant (RFC GW P13, owner
	// ruling Q1), beside open, checked before anything is placed.
	if in.Root != "" && !pol.Roots {
		return workspaceRefusal("not_granted", "this agent's workspace grant does not allow opening a user's own folder (workspace.roots)"+tools.NarrowedByStarter(declared.Roots)), nil
	}
	// discard destroys a durable workspace, which another run may have
	// made: the durable grant too (security review of #2973), checked
	// before anything is read.
	if in.Discard && !pol.Durable {
		return workspaceRefusal("not_granted", "this agent's workspace grant does not allow durable workspaces (workspace.durable), so it may not discard one"+tools.NarrowedByStarter(declared.Durable)), nil
	}
	if w.Manager == nil {
		return workspaceRefusal("workspaces_off", "this runtime serves no workspaces (workspace.mode is off)"), nil
	}
	ident := tools.RunIdentity(ctx)
	owner := lifecycle.Owner{TenantID: ident.TenantID, UserID: ident.UserID, RunID: tools.RunID(ctx), AgentID: ident.AgentID, RootRunID: ident.RootRunID}
	if owner.RunID == "" {
		// Outside a run, only the MCP server's twin names an owner: the
		// session's principal (RFC GW D35).
		po, ok := lifecycle.PrincipalOwnerFrom(ctx)
		if !ok {
			return workspaceRefusal("no_run", "a workspace belongs to a run, and this call has none"), nil
		}
		owner = po
		if !workspaceMCPOps[in.Op] {
			return workspaceRefusal("not_over_mcp", fmt.Sprintf("%s is done inside a run; over the MCP server the workspace tool takes %s", in.Op, strings.Join(WorkspaceMCPOps, ", "))), nil
		}
		if _, _, shared := lifecycle.SplitShared(in.Name); shared {
			return workspaceRefusal("not_over_mcp", "shared workspaces are reached inside a run; over the MCP server only your own"), nil
		}
		// RFC GW P12 ruling Q3: no durable workspace over the MCP server.
		if in.Lifetime == store.WorkspaceLifetimeDurable || in.Discard {
			return workspaceRefusal("not_over_mcp", "durable workspaces are opened inside a run; over the MCP server a workspace ends by the session's release rule"), nil
		}
	}
	switch in.Op {
	case "open":
		return w.open(ctx, owner, pol, in), nil
	case "list":
		return w.list(ctx, owner, pol.Durable), nil
	case "toolchains":
		return w.toolchains(owner, pol), nil
	case "templates":
		return w.templates(ctx, owner, in), nil
	case "delete_template":
		return w.deleteTemplate(ctx, owner, in), nil
	}
	if _, _, shared := lifecycle.SplitShared(in.Name); shared {
		return w.sharedOp(ctx, owner, in), nil
	}
	switch in.Op {
	case "share":
		return w.share(ctx, owner, pol, in), nil
	case "unshare":
		return w.unshare(ctx, owner, in), nil
	}
	// 2. The pin: the calling run's own workspace, or not found.
	row, err := w.Manager.Get(ctx, owner, in.Name)
	if err != nil {
		// A durable workspace of the user that no live run holds is
		// discarded by name (RFC GW §5: release {discard: true}).
		if in.Op == "release" && in.Discard && errors.Is(err, lifecycle.ErrNotFound) {
			// A durable git workspace is discarded only by a run that may
			// take it over (RFC ID ruling Q9).
			git, release, refusal, ok := w.durableGitTakeover(ctx, owner, in)
			if !ok {
				return refusal, nil
			}
			derr := w.Manager.DiscardParked(ctx, owner, in.Name, pol.Engine, pol.Egress, git)
			release()
			if derr != nil {
				return workspaceError(derr, in.Name), nil
			}
			return workspaceOK(map[string]any{"name": in.Name, "released": true, "discarded": true}), nil
		}
		return workspaceError(err, in.Name), nil
	}
	// 3. The worker.
	switch in.Op {
	case "release":
		release, out := w.Manager.Release, map[string]any{"name": row.Name, "released": true}
		if in.Discard {
			release, out["discarded"] = w.Manager.ReleaseDiscard, true
		} else if row.Lifetime == store.WorkspaceLifetimeDurable {
			out["parked"] = true
		}
		if err := release(ctx, row); err != nil {
			return workspaceError(err, in.Name), nil
		}
		return workspaceOK(out), nil
	case "status":
		out := map[string]any{"name": row.Name, "state": string(row.State), "engine": row.Engine}
		withRoot(out, row.Root)
		withEgress(out, row.Egress)
		withChannels(out, row.Channels)
		if row.State == store.WorkspaceReady {
			exists, err := w.Manager.Status(ctx, row)
			if err != nil {
				return workspaceError(err, in.Name), nil
			}
			out["exists"] = exists
		}
		return workspaceOK(out), nil
	case "git_status", "git_diff", "git_log", "git_commit", "git_branch", "git_checkout":
		return w.gitLocal(ctx, row, in, pol.Allows(config.WorkspaceOpWrite)), nil
	case "git_fetch", "git_pull", "git_push":
		return w.gitNetOp(ctx, owner, row, in), nil
	case "exec":
		return w.exec(ctx, row, in), nil
	case "run_cell":
		return w.runCell(ctx, row, in), nil
	case "reset_kernel":
		return w.resetKernel(ctx, row, in), nil
	case "checkpoint", "checkpoints", "restore", "delete_checkpoint":
		return w.checkpointOp(ctx, row, in), nil
	case "fork":
		return w.fork(ctx, owner, pol, row, in), nil
	case "save_template":
		return w.saveTemplate(ctx, owner, row, in), nil
	case "view":
		return w.view(ctx, owner, in), nil
	case "start", "stop", "logs":
		return w.serverOp(ctx, row, in), nil
	case "request":
		return w.request(ctx, row, in), nil
	case "await":
		return w.await(ctx, row, in), nil
	case "channels":
		return w.setChannels(ctx, row, in), nil
	case "expose", "unexpose":
		return w.exposeOp(ctx, owner, in), nil
	case "screenshot":
		return w.screenshot(ctx, owner, in), nil
	}
	return w.fileOp(ctx, row, in), nil
}

// decodeWorkspaceInput decodes the call strictly: an unknown argument, and
// one the op does not take, are refused.
func decodeWorkspaceInput(input json.RawMessage) (workspaceInput, tools.Result, bool) {
	var in workspaceInput
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, workspaceRefusal("invalid_argument", "input: "+err.Error()), false
	}
	allowed, ok := workspaceOpArgs[in.Op]
	if !ok {
		return in, workspaceRefusal("invalid_argument", fmt.Sprintf("unknown op %q", in.Op)), false
	}
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(input, &keys)
	var extra []string
	for k := range keys {
		if k != "op" && !slices.Contains(allowed, k) {
			extra = append(extra, k)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		return in, workspaceRefusal("invalid_argument", fmt.Sprintf("%s does not take %s (it takes %s)", in.Op, strings.Join(extra, ", "), strings.Join(append([]string{"op"}, allowed...), ", "))), false
	}
	if in.Op != "list" && in.Op != "templates" && in.Op != "delete_template" && in.Op != "toolchains" && in.Name == "" {
		return in, workspaceRefusal("invalid_argument", in.Op+" needs name"), false
	}
	return in, tools.Result{}, true
}

// workspaceError turns a lifecycle or dispatch error into a refusal. A
// worker's own words come back as its class and detail; the core's are
// explained.
func workspaceError(err error, name string) tools.Result {
	var held *lifecycle.HeldError
	switch {
	case errors.As(err, &held):
		return workspaceRefusal("held", held.Error())
	case errors.Is(err, lifecycle.ErrDurableOff):
		return workspaceRefusal("durable_off", err.Error())
	case errors.Is(err, lifecycle.ErrDurableLost):
		return workspaceRefusal("lost", err.Error())
	case errors.Is(err, lifecycle.ErrDurableGrant):
		return workspaceRefusal("not_granted", err.Error())
	case errors.Is(err, lifecycle.ErrDurableNoUser), errors.Is(err, lifecycle.ErrDurableTemplate):
		return workspaceRefusal("invalid_argument", err.Error())
	case errors.Is(err, lifecycle.ErrDurableOverMCP), errors.Is(err, lifecycle.ErrRootOverMCP), errors.Is(err, lifecycle.ErrLinkOverMCP):
		return workspaceRefusal("not_over_mcp", err.Error())
	case errors.Is(err, lifecycle.ErrOwnerGone):
		return workspaceRefusal("owner_gone", err.Error())
	case errors.Is(err, lifecycle.ErrSurfaceChannelsParked):
		return workspaceRefusal("conflict", err.Error())
	case errors.Is(err, lifecycle.ErrNoLink):
		return workspaceRefusal("no_link", err.Error())
	case errors.Is(err, lifecycle.ErrRootRefused):
		return workspaceRefusal(workspace.ClassNotOnRoot, err.Error())
	case errors.Is(err, lifecycle.ErrNotFound):
		return workspaceRefusal("not_found", fmt.Sprintf("this run has no workspace named %q; open it first (list shows yours)", name))
	case errors.Is(err, lifecycle.ErrInvalidName):
		return workspaceRefusal("invalid_argument", err.Error())
	case errors.Is(err, lifecycle.ErrLimit):
		return workspaceRefusal("limit", err.Error())
	case errors.Is(err, lifecycle.ErrNotReady):
		return workspaceRefusal("not_ready", err.Error())
	case errors.Is(err, lifecycle.ErrShareNoConnect):
		return workspaceRefusal("not_granted", err.Error()+"; ask its owner to share it with connect")
	case errors.Is(err, lifecycle.ErrNotExposed):
		return workspaceRefusal("not_exposed", err.Error())
	case errors.Is(err, lifecycle.ErrShareReadOnly):
		return workspaceRefusal("read_only_share", err.Error()+"; ask its owner for a read_write share")
	case errors.Is(err, lifecycle.ErrShareTarget), errors.Is(err, lifecycle.ErrShareNoUser):
		return workspaceRefusal("invalid_share_target", err.Error())
	case errors.Is(err, lifecycle.ErrShareLimit):
		return workspaceRefusal("limit", err.Error())
	case errors.Is(err, lifecycle.ErrShareBusy), errors.Is(err, lifecycle.ErrChannelsBusy):
		return workspaceRefusal("busy", err.Error())
	case errors.Is(err, lifecycle.ErrGitAccess):
		return workspaceRefusal("git_access_denied", err.Error())
	case errors.Is(err, lifecycle.ErrGitBranch):
		return workspaceRefusal("invalid_branch", err.Error())
	case errors.Is(err, lifecycle.ErrGitBranchExists):
		return workspaceRefusal("branch_exists", err.Error()+"; name another branch")
	case errors.Is(err, lifecycle.ErrInvalidGitOpen):
		return workspaceRefusal("invalid_argument", err.Error())
	case errors.Is(err, lifecycle.ErrGitUnsupported):
		return workspaceRefusal("not_supported_on_git", err.Error())
	case errors.Is(err, lifecycle.ErrNameTaken):
		return workspaceRefusal("exists", err.Error()+"; fork as another name, or release that one first")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return workspaceRefusal("cancelled", "the call was cancelled before the worker answered")
	}
	var oe *dispatch.OpError
	if !errors.As(err, &oe) {
		// A store fault: its text may name tables or hosts, so only its class.
		return workspaceRefusal("failed", "the runtime could not complete the op; try again")
	}
	switch oe.Class {
	case workspace.ClassWorkerLost:
		return workspaceRefusal(oe.Class, "the worker holding this workspace went away; whether the op took effect is unknown, and the workspace may be gone")
	case workspace.ClassWorkerRevoked:
		return workspaceRefusal(oe.Class, "the worker holding this workspace was detached by the operator; whether the op took effect is unknown")
	case workspace.ClassNotFound:
		return workspaceRefusal("lost", "the workspace's directory is no longer on its worker")
	}
	return workspaceRefusal(oe.Class, oe.Detail)
}

func (w *Workspace) open(ctx context.Context, o lifecycle.Owner, pol tools.WorkspacePolicyValue, in workspaceInput) tools.Result {
	routes, refusal, ok := openEgress(pol, in.Egress)
	if !ok {
		return refusal
	}
	routes, warnings, refusal, ok := w.resolveOpenEgress(ctx, o, routes, in.Egress != nil)
	if !ok {
		return refusal
	}
	req := lifecycle.OpenRequest{Name: in.Name, Engine: pol.Engine, Egress: routes, Lifetime: in.Lifetime, Root: in.Root}
	if len(in.Channels) > 0 {
		// Checked before anything is placed; the lifecycle writes it once
		// the workspace is open (a repeated open replaces it, ruling 11).
		decl, refusal, ok := w.parseChannels(in.Channels)
		if !ok {
			return refusal
		}
		req.Channels = &decl
	}
	// A root is the user's own folder as it is; a git workspace is a clone
	// the runtime makes (RFC GW P11). One workspace is never both.
	if in.Root != "" && in.Repo != "" {
		return workspaceRefusal("invalid_argument", "open takes repo or root, never both: a root is your own folder as it is, not a clone")
	}
	if in.Repo == "" && (in.Branch != "" || in.Base != "" || in.Credential != "") {
		return workspaceRefusal("invalid_argument", "branch, base and credential are for a git workspace: open it with repo")
	}
	if in.Toolchain != "" && in.Toolchains != nil {
		return workspaceRefusal("invalid_argument", "open takes toolchain or toolchains, never both")
	}
	asksToolchains := in.Toolchain != "" || in.Toolchains != nil
	if in.Root != "" {
		// A root is the user's folder as it is: no template, no toolchain
		// (the lifecycle refuses durable, and every other mismatch).
		if in.Template != "" || asksToolchains {
			return workspaceRefusal("invalid_argument", "a root is your folder as it is: open it without template, toolchain or toolchains")
		}
		return w.finishOpen(ctx, o, req, warnings)
	}
	if in.Lifetime == store.WorkspaceLifetimeDurable && in.Root == "" {
		// The user's durable git workspace of the name is taken over, never
		// opened anew (RFC ID part D): its own repository and credential
		// reference are what this run's checks run on.
		git, release, refusal, ok := w.durableGitTakeover(ctx, o, in)
		if !ok {
			return refusal
		}
		defer release()
		req.GitTakeover = git
	}
	if in.Repo != "" && req.GitTakeover == nil {
		if in.Template != "" {
			return workspaceRefusal("invalid_argument", "a git workspace does not start from a template")
		}
		git, release, refusal, ok := w.gitOpen(ctx, o, in)
		if !ok {
			return refusal
		}
		defer release()
		req.Git = &git
	}
	if in.Template != "" {
		if asksToolchains {
			return workspaceRefusal("invalid_argument", "a template names its own toolchains; open it without toolchain or toolchains")
		}
		t, err := w.Manager.FindTemplate(ctx, o, in.Template)
		if err != nil {
			return templateError(err)
		}
		// The grant's toolchains are required on every open (RFC HH D6):
		// added to the template's own for placement. t is this call's copy.
		t.Toolchains = unionToolchains(t.Toolchains, pol.Toolchains)
		req.Template = &t
		return w.finishOpen(ctx, o, req, warnings)
	}
	tc, refusal, ok := openToolchains(in, pol.Toolchains)
	if !ok {
		return refusal
	}
	req.Toolchains = tc
	return w.finishOpen(ctx, o, req, warnings)
}

// generalToolchains are what a general workspace (RFC GW §4.4) needs: an
// open that names no toolchain is placed where both are.
var generalToolchains = []string{"python", "node"}

// openToolchains is what an open's worker must carry (RFC HH §3, §4):
// toolchain, or every name of toolchains (duplicates dropped), with the
// grant's required ones added; or, with neither asked, the grant's alone
// when it names any, else the general workspace's. A grant pinned to cpp and
// cmake wants a C++ worker, not one that must also have node. Any
// well-formed name is taken: it only narrows placement, and an unknown one
// is refused no_worker naming it.
func openToolchains(in workspaceInput, required []string) ([]string, tools.Result, bool) {
	var asked []string
	switch {
	case in.Toolchain != "":
		asked = []string{in.Toolchain}
	case in.Toolchains != nil:
		if len(*in.Toolchains) == 0 {
			return nil, workspaceRefusal("invalid_argument", "toolchains: name at least one, or leave it out for a general workspace"), false
		}
		// Bounded before the dedupe below, which is quadratic.
		if len(*in.Toolchains) > toolchainname.Max {
			return nil, workspaceRefusal("invalid_argument", fmt.Sprintf("toolchains: at most %d", toolchainname.Max)), false
		}
		asked = *in.Toolchains
	case len(required) > 0:
		return slices.Clone(required), tools.Result{}, true
	default:
		return slices.Clone(generalToolchains), tools.Result{}, true
	}
	out := []string{}
	for _, name := range asked {
		if !toolchainname.Valid(name) {
			return nil, workspaceRefusal("invalid_argument", fmt.Sprintf("toolchain %q is not a toolchain name (a lowercase letter, then up to %d lowercase letters, digits, '.', '+', '_' or '-')", name, toolchainname.MaxLen-1)), false
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	out = unionToolchains(out, required)
	if len(out) > toolchainname.Max {
		return nil, workspaceRefusal("invalid_argument", fmt.Sprintf("toolchains: at most %d, your grant's required ones included", toolchainname.Max)), false
	}
	return out, tools.Result{}, true
}

// unionToolchains is a then b's names a lacks, never aliasing either.
func unionToolchains(a, b []string) []string {
	out := slices.Clone(a)
	for _, t := range b {
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

// toolchains lists what a workspace the run opens may ask for (RFC HH §3):
// the toolchains of the workers that could take it, under the run's engine
// requirement, each with its engines. Names only, never a worker.
func (w *Workspace) toolchains(o lifecycle.Owner, pol tools.WorkspacePolicyValue) tools.Result {
	offer := w.Manager.OfferedToolchains(o, pol.Engine)
	names := make([]string, 0, len(offer))
	for name := range offer {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, name := range names {
		out = append(out, map[string]any{"name": name, "engines": offer[name]})
	}
	n := len(out)
	body := map[string]any{"toolchains": out, "general": generalToolchains}
	if len(pol.Toolchains) > 0 {
		// What every open adds (RFC HH §4), and so what an open naming
		// none asks for.
		body["required"], body["general"] = pol.Toolchains, pol.Toolchains
	}
	res := workspaceOK(body)
	res.Count = &n
	return res
}

func (w *Workspace) finishOpen(ctx context.Context, o lifecycle.Owner, req lifecycle.OpenRequest, warnings []string) tools.Result {
	row, err := w.Manager.Open(ctx, o, req)
	var undeclared *lifecycle.ChannelsNotDeclaredError
	if errors.As(err, &undeclared) {
		// The workspace is open: say so, so the model declares again with
		// op=channels instead of opening it again blindly.
		class, detail := refusalParts(workspaceError(undeclared.Err, req.Name))
		if errors.Is(undeclared.Err, lifecycle.ErrNoLink) {
			// op=channels would be refused the same way: the detail's own
			// advice (release and open again) is the way on.
			return workspaceRefusal(class, fmt.Sprintf("the workspace %q (id %s) is open, but its channels were not declared: %s", undeclared.Name, undeclared.ID, detail))
		}
		return workspaceRefusal(class, fmt.Sprintf("the workspace %q (id %s) is open, but its channels were not declared (%s); declare them with op=channels, do not open it again", undeclared.Name, undeclared.ID, detail))
	}
	if err != nil {
		if req.Template != nil {
			return templateError(err)
		}
		return workspaceError(err, req.Name)
	}
	out := map[string]any{"name": row.Name, "state": string(row.State), "engine": row.Engine}
	withRoot(out, row.Root)
	if req.Template != nil {
		out["template"] = req.Template.Name
	}
	withGit(out, row.Git)
	withEgress(out, row.Egress)
	if len(warnings) > 0 {
		out["warnings"] = warnings
	}
	if req.Channels != nil {
		w.declared(ctx, row, out)
	}
	w.withParkedSurface(ctx, row, out)
	return workspaceOK(out)
}

// withParkedSurface adds to a durable open's answer the parked surface the
// workspace keeps (RFC IH §6.13.3), so the run knows there is one to adopt
// or, for another agent of the user, that it stays parked and served.
func (w *Workspace) withParkedSurface(ctx context.Context, row store.WorkspaceRow, out map[string]any) {
	if row.Lifetime != store.WorkspaceLifetimeDurable {
		return
	}
	ps, ok, err := w.Manager.ParkedSurfaceOf(ctx, row)
	if err != nil || !ok {
		return
	}
	out["surface"] = parkedSurfaceEntry(ctx, ps)
}

// parkedSurfaceEntry is a parked surface as the Workspace tool shows it:
// never its tree or data, never who its members are. adoptable says
// whether this run's agent is the one that kept it (D25); it grants
// nothing, since op=adopt checks every grant again.
func parkedSurfaceEntry(ctx context.Context, ps lifecycle.ParkedSurface) map[string]any {
	s := map[string]any{"exposure_id": ps.Exposure.ID, "title": ps.Exposure.Title, "members": ps.Members, "queued_events": ps.QueuedEvents}
	if ps.Exposure.ParkedAt != nil {
		s["parked_since"] = ps.Exposure.ParkedAt.Format(time.RFC3339)
	}
	adoptable := ps.Record.Agent == tools.AgentName(ctx)
	s["adoptable"] = adoptable
	if !adoptable {
		s["note"] = "another agent of your user kept this surface: only a run of that agent adopts it; it stays parked and served"
	}
	return s
}

// parseChannels reads a declaration (RFC HL §2) under workspace.link's
// bound on how many channels a workspace declares.
func (w *Workspace) parseChannels(raw json.RawMessage) (store.WorkspaceChannels, tools.Result, bool) {
	most := w.Link.MaxChannels
	if most <= 0 {
		most = config.DefaultWorkspaceLinkMaxChannels
	}
	decl, err := workspacelink.ParseDeclaration(raw, most)
	if err != nil {
		return nil, workspaceRefusal("invalid_argument", err.Error()), false
	}
	return decl, tools.Result{}, true
}

// setChannels is op=channels: the run's own workspace's declaration
// replaced (RFC HL §2). A channel it stops naming is dropped at once,
// messages and cursors (ruling 12).
func (w *Workspace) setChannels(ctx context.Context, row store.WorkspaceRow, in workspaceInput) tools.Result {
	if len(in.Channels) == 0 {
		return workspaceRefusal("invalid_argument", "channels needs channels: the whole new declaration, or {} for none")
	}
	decl, refusal, ok := w.parseChannels(in.Channels)
	if !ok {
		return refusal
	}
	row, err := w.Manager.SetChannels(ctx, row, decl)
	if err != nil {
		return workspaceError(err, in.Name)
	}
	out := map[string]any{"name": row.Name}
	w.declared(ctx, row, out)
	return workspaceOK(out)
}

// declared answers a declaration just written, by open or op=channels:
// the one place both pass after a successful write. The run's listening
// follows the declaration from here (RFC HL B4): its from: app channels and
// _runtime are listened to, whatever it no longer declares is not. The
// answer says what the run listens to, or that it does not and why (ruling
// 4: a sub-agent or a stateful run reads with subscribe or await). The
// declaration stands either way: a listen that failed is reported, not
// undone.
func (w *Workspace) declared(ctx context.Context, row store.WorkspaceRow, out map[string]any) {
	out["channels"] = map[string]store.WorkspaceChannel{}
	withChannels(out, row.Channels)
	var decl store.WorkspaceChannels
	if row.Channels != nil {
		decl = *row.Channels
	}
	applied, err := tools.ApplyWorkspaceChannels(ctx, row, decl)
	if applied.Off != "" {
		out["listening"] = "off"
		out["listening_reason"] = applied.Off
		return
	}
	listening := applied.Listening
	if listening == nil {
		listening = []string{}
	}
	out["listening"] = listening
	if err != nil {
		// The error may carry the store's or the driver's text: logged in
		// full, never put in the transcript. The listen bound's refusal is
		// the model's to act on, so its own text is kept.
		slog.WarnContext(ctx, "workspace: listen to a declared channel", "workspace", row.ID, "err", err)
		out["listening_error"] = workspaceListenFailed
		if errors.Is(err, tools.ErrChannelListenLimit) {
			out["listening_error"] = tools.ErrChannelListenLimit.Error()
		}
	}
}

// workspaceListenFailed is what the model is told of a listen that failed.
const workspaceListenFailed = "some channels could not be listened to; read them with subscribe or await"

// withChannels names a workspace's declared channels in an answer, by their
// names within it (@<workspace>/<name> in the Channel tool), when it has any.
func withChannels(out map[string]any, ch *store.WorkspaceChannels) {
	if ch != nil {
		out["channels"] = *ch
	}
}

// withRoot names the root a workspace is on (RFC GW P13), by its name only:
// its path is the worker's and never reaches the core.
func withRoot(out map[string]any, root string) {
	if root != "" {
		out["root"] = root
	}
}

// openEgress is the routes an open records (RFC GW §6.3, O4 of the P4 plan):
// absent, every route of the run's grant; a list, that subset, each name
// checked against the grant, duplicates dropped. A name the grant does not
// hold is refused: an agent names routes, it never widens them.
func openEgress(pol tools.WorkspacePolicyValue, asked *[]string) ([]string, tools.Result, bool) {
	if asked == nil {
		return append([]string{}, pol.Egress...), tools.Result{}, true
	}
	out := []string{}
	for _, name := range *asked {
		if !config.ValidEgressRouteName(name) {
			return nil, workspaceRefusal("invalid_argument", fmt.Sprintf("egress: %q is not a route name (lower-case letters, digits and '-', starting with a letter)", name)), false
		}
		if !slices.Contains(pol.Egress, name) {
			return nil, workspaceRefusal("not_granted", fmt.Sprintf("this agent's workspace grant does not name the egress route %q", name)), false
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out, tools.Result{}, true
}

// resolveOpenEgress holds an open's routes to what they reach now (G43),
// through the same resolution a request out meets (Manager.UnresolvedRoutes).
// Named by the call (explicit), a name that reaches no route refuses the
// open no_route with why. Taken from the grant, the names that reach no
// route are dropped and their reasons returned as warnings: the grant is
// the operator's, and a route it names may be added later. The workspace
// then records only what resolves, so a route added after it opened is
// reached by a workspace opened after that.
func (w *Workspace) resolveOpenEgress(ctx context.Context, o lifecycle.Owner, routes []string, explicit bool) ([]string, []string, tools.Result, bool) {
	if len(routes) == 0 {
		return routes, nil, tools.Result{}, true
	}
	missing, err := w.Manager.UnresolvedRoutes(ctx, o.TenantID, o.IsPrincipal(), routes)
	if err != nil {
		return nil, nil, workspaceRefusal("failed", "the egress routes could not be checked: "+err.Error()), false
	}
	if len(missing) == 0 {
		return routes, nil, tools.Result{}, true
	}
	kept, reasons := []string{}, []string{}
	for _, name := range routes {
		if reason, ok := missing[name]; ok {
			reasons = append(reasons, "egress: "+reason)
			continue
		}
		kept = append(kept, name)
	}
	if explicit {
		return nil, nil, workspaceRefusal("no_route", strings.Join(reasons, "; ")), false
	}
	return kept, reasons, tools.Result{}, true
}

// withEgress names a workspace's routes in an answer, when it has any.
func withEgress(out map[string]any, routes []string) {
	if len(routes) > 0 {
		out["egress"] = routes
	}
}

func (w *Workspace) list(ctx context.Context, o lifecycle.Owner, durable bool) tools.Result {
	rows, err := w.Manager.List(ctx, o)
	if err != nil {
		return workspaceError(err, "")
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		e := map[string]any{"name": r.Name, "state": string(r.State), "engine": r.Engine, "created_at": r.CreatedAt.Format(time.RFC3339)}
		if r.Lifetime == store.WorkspaceLifetimeDurable {
			e["lifetime"] = r.Lifetime
		}
		withRoot(e, r.Root)
		withEgress(e, r.Egress)
		if len(r.Shares) > 0 {
			shares := make([]map[string]any, 0, len(r.Shares))
			for _, sh := range r.Shares {
				e := map[string]any{"with": sh.AgentID, "access": sh.Access}
				if sh.Connect {
					e["connect"] = true
				}
				shares = append(shares, e)
			}
			e["shared_with"] = shares
		}
		out = append(out, e)
	}
	n := len(out)
	body := map[string]any{"workspaces": out}
	// What other runs shared with this one, by the name to use.
	shared, err := w.Manager.SharedWith(ctx, o)
	if err != nil {
		return workspaceError(err, "")
	}
	if len(shared) > 0 {
		sw := make([]map[string]any, 0, len(shared))
		for _, s := range shared {
			e := map[string]any{"name": lifecycle.SharedName(s.Row.Name, s.Row.OwnerAgentID), "owner": s.Row.OwnerAgentID, "access": s.Share.Access, "engine": s.Row.Engine}
			if s.Share.Connect {
				e["connect"] = true
			}
			sw = append(sw, e)
		}
		body["shared_with_me"] = sw
	}
	// The user's durable workspaces this run does not hold, so a new run
	// sees what it may open again by name (RFC GW §5). Only with the grant
	// such an open needs; without it the key is absent, not an error.
	if durable {
		parked, truncated, err := w.Manager.ListParked(ctx, o)
		if err != nil {
			return workspaceError(err, "")
		}
		if parked != nil {
			entries := parkedEntries(parked)
			w.withParkedSurfaces(ctx, parked, entries)
			body["parked"] = entries
		}
		if truncated {
			body["parked_truncated"] = true
		}
	}
	res := workspaceOK(body)
	res.Count = &n
	return res
}

// parkedEntries is list's parked: each workspace's name, state and times,
// a git workspace's repository (its URL without any user part, though the
// store keeps none), branch and base, and the other run of the user that
// holds it, by agent id as open's held refusal names it. Never the
// credential reference: open's answer does not carry it either.
func parkedEntries(parked []lifecycle.ParkedWorkspace) []map[string]any {
	out := make([]map[string]any, 0, len(parked))
	for _, p := range parked {
		r := p.Row
		e := map[string]any{"name": r.Name, "state": string(r.State), "engine": r.Engine,
			"created_at": r.CreatedAt.Format(time.RFC3339), "updated_at": r.UpdatedAt.Format(time.RFC3339)}
		if r.Git != nil {
			e["repo"], e["branch"], e["base"] = stripURLUser(r.Git.URL), r.Git.Branch, r.Git.Base
		}
		if p.Held {
			e["held"] = true
			if p.HeldBy != "" {
				e["held_by"] = p.HeldBy
			}
		}
		out = append(out, e)
	}
	return out
}

// withParkedSurfaces names, on each parked entry, the parked surface its
// workspace keeps (RFC IH §6.13.8), so a new run knows there is one to
// adopt. entries is parkedEntries(parked), in its order.
func (w *Workspace) withParkedSurfaces(ctx context.Context, parked []lifecycle.ParkedWorkspace, entries []map[string]any) {
	for i, p := range parked {
		if ps, ok, err := w.Manager.ParkedSurfaceOf(ctx, p.Row); err == nil && ok {
			entries[i]["surface"] = parkedSurfaceEntry(ctx, ps)
		}
	}
}

// stripURLUser drops a URL's user part; a URL that does not parse is left
// out whole rather than shown as it is.
func stripURLUser(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.User = nil
	return u.String()
}

// timeout is a command's or a cell's timeout: timeout_s within the
// operator's ceiling, else the operator's default.
func (w *Workspace) timeout(in workspaceInput) (time.Duration, *tools.Result) {
	def, ceiling := w.ExecDefault, w.ExecMax
	if def <= 0 {
		def = config.DefaultWorkspaceExecTimeoutS * time.Second
	}
	if ceiling <= 0 {
		ceiling = config.DefaultWorkspaceExecMaxTimeout * time.Second
	}
	timeout := def
	if in.TimeoutS != 0 {
		timeout = time.Duration(in.TimeoutS) * time.Second
	}
	if in.TimeoutS < 0 || timeout > ceiling {
		r := workspaceRefusal("invalid_argument", fmt.Sprintf("timeout_s must be from 1 to %d", int(ceiling/time.Second)))
		return 0, &r
	}
	return timeout, nil
}

func (w *Workspace) exec(ctx context.Context, row store.WorkspaceRow, in workspaceInput) tools.Result {
	timeout, bad := w.timeout(in)
	if bad != nil {
		return *bad
	}
	if strings.TrimSpace(in.Command) == "" {
		return workspaceRefusal("invalid_argument", "exec needs command")
	}
	args, _ := json.Marshal(workspace.ExecArgs{Command: in.Command, Cwd: in.Cwd, TimeoutMS: timeout.Milliseconds()})
	res, err := w.Manager.Do(ctx, row, dispatch.Request{Op: workspace.OpExec, Args: args})
	if err != nil {
		return workspaceError(err, in.Name)
	}
	var ea workspace.ExecAnswer
	if json.Unmarshal(res.Output, &ea) != nil {
		return workspaceRefusal(workspace.ClassProtocol, "the worker's answer was not an exec result")
	}
	out := workspaceOK(ea)
	// A command that failed is still an answer to read; it is marked so the
	// model sees it failed, as the Bash tool does.
	out.IsError = ea.ExitCode != 0 || ea.TimedOut
	return out
}

// share shares the run's own workspace with another run of its user (RFC GW
// §5.2). The run must hold share and what the access hands over: a share
// never gives a peer more than its owner may do (D-P8-3).
func (w *Workspace) share(ctx context.Context, o lifecycle.Owner, pol tools.WorkspacePolicyValue, in workspaceInput) tools.Result {
	connect := in.Connect != nil && *in.Connect
	if !lifecycle.ValidShareAccess(in.Access) {
		return workspaceRefusal("invalid_argument", fmt.Sprintf("access %q: want read or read_write", in.Access))
	}
	if !pol.Read || (in.Access == store.WorkspaceShareReadWrite && !pol.Write) {
		return workspaceRefusal("not_granted", fmt.Sprintf("a %s share hands over operations this agent's workspace grant does not hold", in.Access))
	}
	if connect && !pol.Connect {
		return workspaceRefusal("not_granted", "a share with connect hands over requests to your exposed ports, which this agent's workspace grant (workspace.connect) does not allow")
	}
	if in.With == "" {
		return workspaceRefusal("invalid_argument", "share needs with: the agent id of the run to share with")
	}
	peer, err := w.Manager.ResolvePeer(ctx, o, in.With)
	if err != nil {
		return workspaceError(err, in.Name)
	}
	row, err := w.Manager.Share(ctx, o, in.Name, peer, in.Access, connect)
	if err != nil {
		return workspaceError(err, in.Name)
	}
	return workspaceOK(map[string]any{"name": row.Name, "shared_with": peer.AgentID, "access": in.Access, "connect": connect,
		"their_name": lifecycle.SharedName(row.Name, o.AgentID)})
}

func (w *Workspace) unshare(ctx context.Context, o lifecycle.Owner, in workspaceInput) tools.Result {
	if in.With == "" {
		return workspaceRefusal("invalid_argument", "unshare needs with: the agent id the workspace was shared with")
	}
	removed, err := w.Manager.Unshare(ctx, o, in.Name, in.With)
	if err != nil {
		return workspaceError(err, in.Name)
	}
	return workspaceOK(map[string]any{"name": in.Name, "with": in.With, "unshared": removed})
}

// sharedOp is an op on a workspace another run shared with this one: only
// the file ops of workspaceSharedOps, a write only through a read_write
// share, and the run's own grant applies on top (checked in Execute).
func (w *Workspace) sharedOp(ctx context.Context, o lifecycle.Owner, in workspaceInput) tools.Result {
	if in.Op == "request" {
		// Through a share with connect, to a port the owner exposed; the
		// tunnel then checks the port at the dial as for the owner.
		row, err := w.Manager.ConnectShared(ctx, o, in.Name, in.Port)
		if err != nil {
			return workspaceSharedError(err, in.Name)
		}
		return w.request(ctx, row, in)
	}
	if !workspaceSharedOps[in.Op] {
		return workspaceRefusal("not_shared_op", fmt.Sprintf("%s is not done on a workspace shared with you: a share allows read, glob, grep, and write and edit with read_write; never commands", in.Op))
	}
	if strings.HasPrefix(in.Op, "git_") {
		// A git workspace's reads, never a change to it, whatever the share
		// allows for files (P11 plan §3.7).
		if err := w.Manager.UseShared(ctx, o, in.Name, false, wsHookRead, "Workspace"); err != nil {
			return workspaceSharedError(err, in.Name)
		}
		row, err := w.Manager.Resolve(ctx, o, in.Name, false)
		if err != nil {
			return workspaceSharedError(err, in.Name)
		}
		return w.gitLocal(ctx, row, in, false)
	}
	write := in.Op == workspace.OpWrite || in.Op == workspace.OpEdit
	hookOp := wsHookRead
	if write {
		hookOp = wsHookWrite
	}
	if err := w.Manager.UseShared(ctx, o, in.Name, write, hookOp, "Workspace"); err != nil {
		return workspaceSharedError(err, in.Name)
	}
	if in.Op == "view" {
		return w.view(ctx, o, in)
	}
	row, err := w.Manager.Resolve(ctx, o, in.Name, write)
	if err != nil {
		return workspaceSharedError(err, in.Name)
	}
	return w.fileOp(ctx, row, in)
}

// workspaceSharedError is workspaceError for a shared name: not found says
// so without telling a missing share from a missing workspace.
func workspaceSharedError(err error, name string) tools.Result {
	if errors.Is(err, lifecycle.ErrNotFound) {
		return workspaceRefusal("not_found", fmt.Sprintf("no workspace %q is shared with this run (list shows those that are)", name))
	}
	return workspaceError(err, name)
}

func (w *Workspace) fileOp(ctx context.Context, row store.WorkspaceRow, in workspaceInput) tools.Result {
	req := dispatch.Request{Op: in.Op}
	var args any
	switch in.Op {
	case workspace.OpRead:
		args = workspace.ReadArgs{Path: in.Path, Offset: in.Offset, Limit: in.Limit, LineNumbers: in.LineNumbers}
	case workspace.OpWrite:
		args = workspace.WriteArgs{Path: in.Path, Content: in.Content}
	case workspace.OpEdit:
		args = workspace.EditArgs{Path: in.Path, OldString: in.OldString, NewString: in.NewString, ReplaceAll: in.ReplaceAll}
	case workspace.OpGlob:
		args = workspace.GlobArgs{Pattern: in.Pattern, Path: in.Path}
	case workspace.OpGrep:
		args = workspace.GrepArgs{Pattern: in.Pattern, Path: in.Path, Glob: in.Glob, OutputMode: in.OutputMode,
			CaseInsensitive: in.CaseInsensitive, Multiline: in.Multiline, HeadLimit: in.HeadLimit,
			After: in.After, Before: in.Before, Context: in.Context}
	}
	b, _ := json.Marshal(args)
	if in.Op == workspace.OpWrite || in.Op == workspace.OpEdit {
		// A file body can be larger than an OpStart should carry.
		req.Input = bytes.NewReader(b)
	} else {
		req.Args = b
	}
	res, err := w.Manager.Do(ctx, row, req)
	if err != nil {
		return workspaceError(err, in.Name)
	}
	var fa workspace.FileAnswer
	if json.Unmarshal(res.Output, &fa) != nil {
		return workspaceRefusal(workspace.ClassProtocol, "the worker's answer was not a file result")
	}
	return tools.Result{Text: fa.Text, Count: fa.Count}
}
