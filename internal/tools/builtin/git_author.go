package builtin

import (
	"context"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/gitsource/gitrepo"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/useraddr"
)

// GitAuthorDirectory is what the commit author is read from: the user row
// (its display name) and the user's sign-in identities (their addresses).
// The store implements it.
type GitAuthorDirectory = useraddr.Directory

// GitAuthor is the operator's git.author policy (RFC ID part A), shared by
// the Git tool and the Workspace tool. Nil, or mode operator, commits as
// before: the operator's identity, or the agent's, as author and committer.
type GitAuthor struct {
	// Config is git.author, resolved.
	Config config.GitAuthorConfig
	// Directory is late-bound with the store; nil reads no row, and the
	// person is named by the fallbacks alone.
	Directory GitAuthorDirectory
	// Deployment holds the shared tenant's label (RFC IF Q3a), set at boot
	// from the stored deployment id; shared with Context op=self and the
	// HTTP server so all of them name the address a commit uses.
	Deployment *useraddr.DeploymentLabel
}

// identity is who a commit is by. committer is today's signature
// (commitSignature). In mode user, for a run that acts for a user and may use
// that user's scope, author is the person and person is true; otherwise
// author is committer. Never the model's choice.
func (a *GitAuthor) identity(ctx context.Context, opName, opEmail string) (author, committer gitrepo.Signature, person bool) {
	committer = commitSignature(ctx, opName, opEmail)
	if a == nil {
		return committer, committer, false
	}
	ri := tools.RunIdentity(ctx)
	if !commitsAsUser(a.Config, ri) {
		return committer, committer, false
	}
	name, email := a.person(ctx, ri.TenantID, ri.UserID)
	return gitrepo.Signature{Name: name, Email: email, When: committer.When}, committer, true
}

// commitsAsUser reports whether a commit by the run ri names its user as
// author: git.author mode user and a run that acts for a user. A run that
// may not use its user's scope (a channel-hook run, one started by someone
// acting for another user, one steered by someone other than its user)
// does not commit as that user either. Context op=self asks the same.
func commitsAsUser(c config.GitAuthorConfig, ri tools.RunIdentityValue) bool {
	return c.Mode == config.GitAuthorModeUser && ri.UserID != "" && !ri.NoUserScope()
}

// person is the name and address a commit names the user by: useraddr's
// Author under this git.author policy, the same answer the user read, /v1/_me
// and Context op=self report (RFC IF).
func (a *GitAuthor) person(ctx context.Context, tenant, subject string) (name, email string) {
	au := GitAuthorPolicy(a.Config, a.Deployment).Author(ctx, a.Directory, tenant, subject)
	return au.Name, au.Email
}

// GitAuthorPolicy is the naming part of a resolved git.author block, with
// the shared tenant's label: git.author.deployment_label when pinned, else
// the one d holds (RFC IF Q3).
func GitAuthorPolicy(c config.GitAuthorConfig, d *useraddr.DeploymentLabel) useraddr.Policy {
	return useraddr.Policy{
		Domain: c.Domain, TenantInAddress: c.TenantInAddressOn(), EmailGates: c.EmailGates,
		SharedTenantLabel: d.Resolve(c.DeploymentLabel),
	}
}

// gitHeaderSafe is s with the characters a commit header cannot carry (<, >,
// line breaks, NUL) dropped and its spaces trimmed.
func gitHeaderSafe(s string) string { return useraddr.HeaderSafe(s) }

// withAgentTrailer adds a trailer naming the agent, for a commit whose
// author is a person, in the paragraph of the run's trailer when the
// message ends with it. A message that already carries it is left alone (an
// amend), as withRunTrailer does.
func withAgentTrailer(msg, agent string) string {
	if agent = gitHeaderSafe(agent); agent == "" {
		agent = "loomcycle"
	}
	trailer := "Loomcycle-Agent: " + agent
	if strings.Contains(msg, trailer) {
		return msg
	}
	msg = strings.TrimRight(msg, "\n")
	last := msg[strings.LastIndexByte(msg, '\n')+1:]
	if strings.HasPrefix(last, "Loomcycle-Run: ") {
		return msg + "\n" + trailer + "\n"
	}
	return msg + "\n\n" + trailer + "\n"
}

// commitAgent is the agent name the agent trailer carries: commitSignature's.
func commitAgent(ctx context.Context) string {
	if agent := tools.AgentName(ctx); agent != "" {
		return agent
	}
	return "loomcycle"
}
