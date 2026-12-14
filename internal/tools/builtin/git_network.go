package builtin

// git_network.go — the checks and plumbing every git network operation passes,
// shared by the Git tool and by document sync (RFC IC 3.5, P0 seam B).
//
// The Git tool needs a run: its agent's git_remote grant and a bound volume.
// Document sync has neither; it acts for a binding's subject outside any run.
// What both must keep is the same: the operator's host lists, the URL check,
// the access-control question on git:<host>/<path>, a credential resolved only
// for a URL it covers, the slots, the byte caps, and an audit line per attempt,
// refused ones included. RunNetwork is that part, taking who the operation acts
// for (the audit event, the access-control set, the identity on ctx that the
// credential resolves for) from its caller.

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/gitsource"
	"github.com/denn-gubsky/loomcycle/internal/gitsource/gitrepo"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// GitNetworkCall is one network operation as RunNetwork takes it.
type GitNetworkCall struct {
	// Op names the operation (clone, fetch, pull, push, ls_remote,
	// submodule_update); the audit action is git_<Op>. Push reaches the push
	// hosts with the push resolver; every other op the fetch hosts.
	Op string
	// URL is dialled; it is validated here.
	URL string
	// Credential is a "$cred:" or "$ghapp:" reference, resolved for the
	// identity on ctx and this URL only; "" is anonymous.
	Credential string
	// ACL is the rule set asked fetch or push on git:<host>/<path>; nil asks
	// nothing (no access control in force). ACLHolder names whose rules they
	// are, in the refusal's detail.
	ACL       *authz.Effective
	ACLHolder string
	// Event is the audit record, started by the caller with who the operation
	// acts for; RunNetwork fills in the host, repository and outcome.
	Event audit.Event
}

// GitNetworkError is a refused or failed network operation: its class, as the
// Git tool reports it, and a detail safe to show (never a server's words).
type GitNetworkError struct {
	Class  string
	Detail string
}

func (e *GitNetworkError) Error() string {
	if e.Detail == "" {
		return e.Class
	}
	return e.Class + ": " + e.Detail
}

// gitNetworkPrecheck is the part of RunNetwork that needs no URL: whether the
// operator turned the network, and push, on. The Git tool asks it before it
// resolves a repository, so those refusals come first, as they always did.
func (g *Git) gitNetworkPrecheck(push bool) *GitNetworkError {
	src := g.Source
	if src == nil || len(src.Hosts) == 0 || src.Transport == nil {
		return &GitNetworkError{Class: "git_network_disabled", Detail: "the operator has not enabled git hosts (LOOMCYCLE_GIT_SOURCE_HOSTS)"}
	}
	if push && len(g.PushHosts) == 0 {
		return &GitNetworkError{Class: "git_push_disabled", Detail: "the operator has not enabled push (LOOMCYCLE_GIT_PUSH_HOSTS)"}
	}
	return nil
}

// RunNetwork checks call and, when everything allows it, runs fn with the
// bound gitrepo.Network. fn returns the refs it updated (for the audit line)
// and its error, which is classified here. Every attempt is audited. A nil
// answer is success.
func (g *Git) RunNetwork(ctx context.Context, call GitNetworkCall, fn func(context.Context, gitrepo.Network) ([]gitrepo.RefUpdate, error)) *GitNetworkError {
	ev := call.Event
	ev.Action = "git_" + call.Op
	ev.GitCredential = call.Credential
	ev.GitRepository = redactURLPath(call.URL)
	push := call.Op == "push"
	deny := func(class, detail string) *GitNetworkError {
		ev.GitOutcome = class
		g.record(ev)
		return &GitNetworkError{Class: class, Detail: detail}
	}
	if e := g.gitNetworkPrecheck(push); e != nil {
		return deny(e.Class, e.Detail)
	}
	src := g.Source
	hosts := src.Hosts
	need := "fetch"
	if push {
		hosts, need = g.PushHosts, "push"
	}
	timeout := src.Timeout
	if timeout <= 0 {
		timeout = gitOpTimeoutFallback
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	host, err := gitsource.ValidateURL(call.URL)
	if err != nil {
		return deny("invalid_argument", strings.TrimPrefix(err.Error(), gitsource.ErrInvalidRequest.Error()+": "))
	}
	ev.GitHost = host
	if !hostListed(hosts, host) {
		return deny("host_not_allowed", "")
	}
	// The access-control rules on the remote (RFC FY Part E): fetch or push of
	// git:<host>/<path>, after the operator's host lists, which they narrow and
	// never widen.
	if res := gitACLResource(host, call.URL); !tools.ACLAllowsInstance(ctx, call.ACL, need, res) {
		return deny("acl_denied", fmt.Sprintf("the access-control rules of %s do not allow %s of %s", call.ACLHolder, need, res.Name))
	}
	// The credential, resolved for the identity on ctx and this URL only.
	var username, token string
	if call.Credential != "" {
		resolve := src.Credential
		if push {
			resolve = g.PushCredential
		}
		var class, detail string
		if username, token, class, detail, _ = resolveGitCredential(ctx, resolve, call.Credential, call.URL, host); class != "" {
			return deny(class, detail)
		}
	}
	if src.Slots != nil {
		select {
		case src.Slots <- struct{}{}:
			defer func() { <-src.Slots }()
		case <-ctx.Done():
			return deny("timeout", "waiting for a free git slot")
		}
	}
	spool, err := os.MkdirTemp("", "loomcycle-git-")
	if err != nil {
		return deny("git_failed", "spool directory")
	}
	defer os.RemoveAll(spool)

	n := gitrepo.Network{
		URL: call.URL, Username: username, Token: token,
		Guard: gitsource.Guard{
			Host: host, Transport: src.Transport,
			MaxReadBytes: src.MaxBytes, MaxWriteBytes: gitFetchUploadBytes,
		},
		MaxObjectBytes: src.MaxObjectBytes,
		SpoolDir:       spool,
	}
	if push {
		n.Guard.MaxWriteBytes = g.PushMaxBytes
		if n.Guard.MaxWriteBytes <= 0 {
			n.Guard.MaxWriteBytes = gitDefaultPushBytes
		}
	}
	refs, err := fn(ctx, n)
	if err != nil {
		class := gitrepo.Class(err)
		ev.GitOutcome = class
		g.record(ev)
		// The detail can hold a server's words: the operator's log only.
		slog.WarnContext(ctx, "git: network op failed", "op", call.Op, "url", redactURLPath(call.URL), "host", host, "err", err)
		if class == gitrepo.ErrNotFastForward.Error() || class == gitrepo.ErrWorktreeDirty.Error() ||
			class == gitrepo.ErrInvalidArgument.Error() || class == gitrepo.ErrAlreadyExists.Error() {
			return &GitNetworkError{Class: class, Detail: localDetail(err)}
		}
		return &GitNetworkError{Class: class}
	}
	ev.GitOutcome = "ok"
	for _, u := range refs {
		ev.GitRefs = append(ev.GitRefs, u.Name)
	}
	g.record(ev)
	return nil
}
