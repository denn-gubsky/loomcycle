package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/gitsource"
	"github.com/denn-gubsky/loomcycle/internal/gitsource/gitrepo"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// workspace_git.go — a git workspace's network ops in the Workspace tool
// (RFC GW P11 plan §3.3, §3.6, §3.7): open with a repo, git_fetch, git_pull
// and git_push. Their checks run here, in the run, as the Git tool runs them:
// the agent's git_remote, the operator's host list (the push list for a
// push), the user's access-control rules on git:<host>/<path>, then the
// credential, resolved for this run and this repository only. The resolved
// token goes on the op's ticket in the core's memory; the worker never holds
// it. Every call of one writes one audit line, a refused one too.

// gitNetworkCall reports whether in is a network op of a git workspace.
func gitNetworkCall(in workspaceInput) bool {
	switch in.Op {
	case "git_fetch", "git_pull", "git_push":
		return true
	case "open":
		return in.Repo != ""
	}
	return false
}

// durableCall reports whether in may take over a durable workspace: a
// durable open, or a discard.
func durableCall(in workspaceInput) bool {
	return in.Op == "open" && in.Lifetime == store.WorkspaceLifetimeDurable || in.Op == "release" && in.Discard
}

// gitNetCheck is what the checks of one network op settle.
type gitNetCheck struct {
	username, token string
	// credentialGone is set on a refusal whose credential no longer exists
	// (ErrGitCredentialNotFound); the refusal itself does not say so.
	credentialGone bool
	release        func()
	timeout        time.Duration
}

// checkGitNet runs a network op's checks on rawURL with the credential
// reference cred: fetch for open, git_fetch and git_pull, push for git_push.
// release frees the git slot it holds.
func (w *Workspace) checkGitNet(ctx context.Context, o lifecycle.Owner, push bool, rawURL, cred string) (gitNetCheck, tools.Result, bool) {
	no := func(class, detail string) (gitNetCheck, tools.Result, bool) {
		return gitNetCheck{}, workspaceRefusal(class, detail), false
	}
	if ev := gitAuditOf(ctx); ev != nil {
		ev.GitCredential = cred
		if host, err := gitsource.ValidateURL(rawURL); err == nil {
			ev.GitHost, ev.GitRepository = host, redactURLPath(rawURL)
		}
	}
	// A principal has no run, no git_remote and no agent for the
	// resolver (P11 plan G15).
	if o.IsPrincipal() {
		return no("not_over_mcp", "a git workspace's network ops run inside a run; over the MCP server only general workspaces")
	}
	need := "fetch"
	if push {
		need = "push"
	}
	if !tools.PolicyOf(ctx).GitRemote.Allows(need) {
		return no("git_remote_not_allowed", fmt.Sprintf("this agent's git_remote does not include %q", need)+
			tools.NarrowedByStarter(tools.PolicyOf(ctx).Declared.GitRemote.Allows(need)))
	}
	src := w.GitSource
	if src == nil || len(src.Hosts) == 0 {
		return no("git_network_disabled", "the operator has not enabled git hosts (LOOMCYCLE_GIT_SOURCE_HOSTS)")
	}
	hosts, resolve := src.Hosts, src.Credential
	if push {
		if len(w.GitPushHosts) == 0 {
			return no("git_push_disabled", "the operator has not enabled push (LOOMCYCLE_GIT_PUSH_HOSTS)")
		}
		hosts, resolve = w.GitPushHosts, w.GitPushCredential
	}
	host, err := gitsource.ValidateURL(rawURL)
	if err != nil {
		return no("invalid_argument", "repo: "+strings.TrimPrefix(err.Error(), gitsource.ErrInvalidRequest.Error()+": "))
	}
	if !hostListed(hosts, host) {
		return no("host_not_allowed", "")
	}
	if res := gitACLResource(host, rawURL); !tools.ACLAllowsInstance(ctx, tools.CallerACL(ctx), need, res) {
		return no("acl_denied", fmt.Sprintf("the access-control rules of the user who started this run do not allow %s of %s", need, res.Name))
	}
	var c gitNetCheck
	if cred != "" {
		var class, detail string
		var gone bool
		if c.username, c.token, class, detail, gone = resolveGitCredential(ctx, resolve, cred, rawURL, host); class != "" {
			return gitNetCheck{credentialGone: gone}, workspaceRefusal(class, detail), false
		}
	}
	c.release = func() {}
	if src.Slots != nil {
		select {
		case src.Slots <- struct{}{}:
			c.release = func() { <-src.Slots }
		case <-ctx.Done():
			return no("timeout", "waiting for a free git slot")
		}
	}
	c.timeout = src.Timeout
	if c.timeout <= 0 {
		c.timeout = gitOpTimeoutFallback
	}
	return c, tools.Result{}, true
}

// gitOpen checks an open's repository and resolves its credential. release
// frees the git slot the open holds; call it when the open returns.
func (w *Workspace) gitOpen(ctx context.Context, o lifecycle.Owner, in workspaceInput) (lifecycle.GitOpen, func(), tools.Result, bool) {
	c, res, ok := w.checkGitNet(ctx, o, false, in.Repo, in.Credential)
	if !ok {
		return lifecycle.GitOpen{}, nil, res, false
	}
	src := w.GitSource
	return lifecycle.GitOpen{URL: in.Repo, Branch: in.Branch, BaseRef: in.Base, Credential: in.Credential,
		Username: c.username, Token: c.token, MaxObjectBytes: src.MaxObjectBytes, MaxReadBytes: src.MaxBytes,
		Timeout: c.timeout, Push: w.GitPush}, c.release, tools.Result{}, true
}

// durableGitTakeover runs, for the user's durable git workspace of in.Name,
// the checks a run must pass to take it over (RFC ID part D, ruling Q9):
// the agent's git_remote fetch, the operator's host list and the user's
// access-control rules on the row's own repository, and the row's own
// credential reference resolved for this run. The run is the user's own,
// since only the user's row is found. It answers nil, ok, for no durable
// workspace of the name, one that is not a git workspace, and one this run
// holds already. An open that names repo, credential, branch or base must
// name the row's own. A discard whose recorded credential was deleted skips
// that credential's proof alone (see below). release frees the git slot the
// checks hold.
func (w *Workspace) durableGitTakeover(ctx context.Context, o lifecycle.Owner, in workspaceInput) (*lifecycle.GitTakeover, func(), tools.Result, bool) {
	none := func() {}
	row, err := w.Manager.GetDurable(ctx, o, in.Name)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return nil, none, tools.Result{}, true
	}
	if err != nil {
		return nil, nil, workspaceError(err, in.Name), false
	}
	if row.Git == nil {
		// A general workspace; a git row with no record is refused by the
		// lifecycle's own grant check.
		return nil, none, tools.Result{}, true
	}
	g := row.Git
	if in.Op == "open" && in.Repo != "" {
		switch {
		case in.Repo != g.URL:
			return nil, nil, workspaceRefusal("exists", fmt.Sprintf("your durable %q is on another repository; open it without repo, or name another workspace", in.Name)), false
		case in.Credential != g.Credential, in.Branch != "" && in.Branch != g.Branch, in.Base != "" && in.Base != g.BaseRef:
			return nil, nil, workspaceRefusal("invalid_argument", fmt.Sprintf("your durable %q keeps the credential, branch and base it was opened with; open it without repo, or with those", in.Name)), false
		}
	}
	if row.OwnerKind == store.WorkspaceOwnerRun && row.OwnerRunID == o.RunID {
		return nil, none, tools.Result{}, true
	}
	if ev := gitAuditOf(ctx); ev != nil {
		ev.WorkspaceID, ev.WorkspaceOwnerRunID = row.ID, row.OwnerRunID
	}
	c, res, ok := w.checkGitNet(ctx, o, false, g.URL, g.Credential)
	if !ok {
		if in.Op != "release" || !in.Discard || !c.credentialGone {
			return nil, nil, res, false
		}
		// Ruling Q9, amended 2026-12-14: a deleted credential would leave
		// the user's own workspace neither openable nor discardable. A
		// discard only removes what is the user's own and asks the forge
		// nothing, so it goes ahead with every other check of the
		// takeover passed; the credential's proof is skipped, and the
		// audit line says so. Only a credential that no longer exists
		// (ErrGitCredentialNotFound) counts: one placed for another agent,
		// a store fault, no resolver, a misnamed App config and every
		// other refusal still refuse, as does an open.
		if c, res, ok = w.checkGitNet(ctx, o, false, g.URL, ""); !ok {
			return nil, nil, res, false
		}
		if ev := gitAuditOf(ctx); ev != nil {
			ev.GitCredential, ev.GitProofSkipped = g.Credential, "credential_deleted"
		}
		return &lifecycle.GitTakeover{URL: g.URL, Credential: g.Credential, Timeout: c.timeout}, c.release, tools.Result{}, true
	}
	return &lifecycle.GitTakeover{URL: g.URL, Credential: g.Credential, Username: c.username, Token: c.token, Timeout: c.timeout}, c.release, tools.Result{}, true
}

// gitNetOp runs git_fetch, git_pull or git_push on the run's own workspace
// row, with the row's repository and credential reference.
func (w *Workspace) gitNetOp(ctx context.Context, o lifecycle.Owner, row store.WorkspaceRow, in workspaceInput) tools.Result {
	ev := gitAuditOf(ctx)
	if ev != nil {
		ev.WorkspaceID, ev.WorkspaceOwnerRunID = row.ID, row.OwnerRunID
	}
	if row.Kind != store.WorkspaceKindGit || row.Git == nil {
		return workspaceRefusal("not_a_git_workspace", fmt.Sprintf("%q is no git workspace; open one with repo", row.Name))
	}
	push := in.Op == "git_push"
	if in.Force && !push {
		return workspaceRefusal("invalid_argument", "force is for git_push")
	}
	c, res, ok := w.checkGitNet(ctx, o, push, row.Git.URL, row.Git.Credential)
	if !ok {
		return res
	}
	defer c.release()
	n := lifecycle.GitNet{Username: c.username, Token: c.token, MaxObjectBytes: w.GitSource.MaxObjectBytes,
		MaxReadBytes: w.GitSource.MaxBytes, Timeout: c.timeout, Push: w.GitPush}
	var out lifecycle.GitNetResult
	var err error
	switch in.Op {
	case "git_fetch":
		out, err = w.Manager.GitFetch(ctx, row, n)
	case "git_pull":
		out, err = w.Manager.GitPull(ctx, row, n)
	default:
		out, err = w.Manager.GitPush(ctx, row, n, in.Force)
	}
	if err != nil {
		var oe *dispatch.OpError
		if errors.As(err, &oe) && oe.Class == "non_fast_forward" && in.Op == "git_pull" {
			return workspaceRefusal(oe.Class, oe.Detail+"; the fetched commits are in origin/*: merge or rebase with exec (git merge, git rebase), then push")
		}
		return workspaceError(err, row.Name)
	}
	if ev != nil {
		ev.GitRefs = out.Updated
	}
	body := map[string]any{"name": row.Name, "op": in.Op, "up_to_date": out.UpToDate, "updated": out.Updated}
	if out.Head != "" {
		body["head"] = out.Head
	}
	return workspaceOK(body)
}

// withGit names a git workspace's repository in an answer: its URL, its own
// branch, the commit it started at and the forge's default branch. Never the
// credential's value; its reference is the caller's own.
func withGit(out map[string]any, g *store.WorkspaceGit) {
	if g == nil {
		return
	}
	out["repo"], out["branch"], out["base"] = g.URL, g.Branch, g.Base
	if g.DefaultBranch != "" {
		out["default_branch"] = g.DefaultBranch
	}
}

// ---- the audit line ----

type gitAuditKey struct{}

func withGitAudit(ctx context.Context, ev *audit.Event) context.Context {
	return context.WithValue(ctx, gitAuditKey{}, ev)
}

// gitAuditOf is the audit line the call fills in, nil outside a network op.
func gitAuditOf(ctx context.Context) *audit.Event {
	ev, _ := ctx.Value(gitAuditKey{}).(*audit.Event)
	return ev
}

// gitAuditEvent starts a network op's line: who, which op, which run, which
// workspace by name. Names and references only, never a credential's value.
func (w *Workspace) gitAuditEvent(ctx context.Context, in workspaceInput) audit.Event {
	ident := tools.RunIdentity(ctx)
	ev := audit.Event{
		TS: time.Now().UTC(), Action: "workspace_git", WorkspaceOp: in.Op,
		ActorTenant: ident.TenantID, ActorSubject: ident.UserID, TargetTenant: ident.TenantID,
		TargetName: "workspace:" + in.Name, GitRunID: tools.RunID(ctx), GitAgent: tools.AgentName(ctx),
	}
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		ev.ActorTenant, ev.ActorSubject, ev.ActorTokenSuffix = p.TenantID, p.Subject, p.TokenSuffix
	}
	return ev
}

// recordGit writes the line with the call's outcome: ok, or its refusal's
// class.
func (w *Workspace) recordGit(ev audit.Event, res tools.Result) {
	ev.GitOutcome = "ok"
	if res.IsError {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal([]byte(res.Text), &e)
		ev.GitOutcome = e.Error
	}
	if w.GitAudit == nil {
		return
	}
	if err := w.GitAudit.Record(ev); err != nil {
		slog.Error("workspace: git audit record failed", "err", err)
	}
}

// ---- the local ops ----

// The bounds of the local ops' answers (P11 plan §3.7).
const (
	gitDiffMaxBytes = 1 << 20
	gitLogDefault   = 50
	gitLogCeiling   = 200
)

// gitLogMax is a log's commit count: the default when none is asked, at
// most the ceiling.
func gitLogMax(n int) int {
	switch {
	case n <= 0:
		return gitLogDefault
	case n > gitLogCeiling:
		return gitLogCeiling
	}
	return n
}

// gitLocal runs git_status, git_diff, git_log, git_commit, git_branch or
// git_checkout on row's repository. mayWrite is whether the caller may
// change it: the owner with the write grant. A commit, a checkout and a new
// branch are refused without it here too, whatever let the call this far
// (a share reaches this with mayWrite false).
func (w *Workspace) gitLocal(ctx context.Context, row store.WorkspaceRow, in workspaceInput, mayWrite bool) tools.Result {
	if row.Kind != store.WorkspaceKindGit || row.Git == nil {
		return workspaceRefusal("not_a_git_workspace", fmt.Sprintf("%q is no git workspace; open one with repo", row.Name))
	}
	changes := in.Op == "git_commit" || in.Op == "git_checkout" || (in.Op == "git_branch" && in.Create != "")
	if changes && !mayWrite {
		return workspaceRefusal("not_granted", in.Op+" changes the repository: it needs the owner's workspace write grant")
	}
	a := workspace.GitLocalArgs{Mirror: row.Git.Mirror, URL: row.Git.URL, Branch: row.Git.Branch, Op: strings.TrimPrefix(in.Op, "git_")}
	req := dispatch.Request{Op: workspace.OpGitLocal, MaxOutput: 2 * gitDiffMaxBytes}
	person := false
	switch in.Op {
	case "git_diff":
		a.Path, a.Staged, a.Rev, a.MaxBytes = in.Path, in.Staged, in.Rev, gitDiffMaxBytes
	case "git_log":
		a.Rev, a.Max = in.Rev, gitLogMax(in.Max)
	case "git_commit":
		if in.Untracked && !in.All {
			return workspaceRefusal("invalid_argument", "untracked stages new files on top of all; pass all too")
		}
		var author, committer gitrepo.Signature
		author, committer, person = w.GitAuthor.identity(ctx, w.GitAuthorName, w.GitAuthorEmail)
		a.Message, a.Paths, a.All, a.Untracked = withRunTrailer(in.Message, tools.RunID(ctx)), in.Paths, in.All, in.Untracked
		a.AuthorName, a.AuthorEmail, a.When = author.Name, author.Email, author.When.Unix()
		if person {
			// An older worker drops the committer and would write the
			// person as both: the dispatcher refuses it before sending.
			a.Message = withAgentTrailer(a.Message, commitAgent(ctx))
			a.CommitterName, a.CommitterEmail = committer.Name, committer.Email
			req.MinProtocol = workspace.CommitterProtocolVersion
		}
		if a.Untracked {
			// An older worker drops the flag and commits without the new
			// files: the dispatcher refuses it before sending.
			req.MinProtocol = max(req.MinProtocol, workspace.UntrackedProtocolVersion)
		}
	case "git_branch":
		a.Create, a.From = in.Create, in.From
	case "git_checkout":
		if (in.Branch == "") == (in.Rev == "") {
			return workspaceRefusal("invalid_argument", "git_checkout takes branch, or rev for a detached checkout")
		}
		a.To, a.Detach = in.Branch, in.Rev != ""
		if a.Detach {
			a.To = in.Rev
		}
	}
	b, err := json.Marshal(a)
	if err != nil {
		return workspaceRefusal("failed", "could not encode the op")
	}
	req.Args = b
	res, err := w.Manager.Do(ctx, row, req)
	if err != nil {
		var oe *dispatch.OpError
		if errors.As(err, &oe) && oe.Class == workspace.ClassProtocolTooOld && a.Untracked {
			return workspaceRefusal(oe.Class, fmt.Sprintf("untracked stages new files, and the worker holding %q is too old to stage them (%s); "+
				"nothing was committed: upgrade the worker to this release, or stage the new files with paths", row.Name, oe.Detail))
		}
		if person && errors.As(err, &oe) && oe.Class == workspace.ClassProtocolTooOld {
			return workspaceRefusal(oe.Class, fmt.Sprintf("git.author mode user records the person as author and the operator as committer, "+
				"and the worker holding %q is too old to keep them apart (%s); nothing was committed: upgrade the worker to this release", row.Name, oe.Detail))
		}
		return workspaceError(err, row.Name)
	}
	return tools.Result{Text: string(res.Output)}
}
