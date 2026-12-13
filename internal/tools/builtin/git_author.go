package builtin

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/gitsource/gitrepo"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// GitAuthorDirectory is what the commit author is read from: the user row
// (its display name) and the user's sign-in identities (their addresses).
// The store implements it.
type GitAuthorDirectory interface {
	UserGet(ctx context.Context, tenantID, subject string) (store.UserRow, error)
	UserIdentityListSubject(ctx context.Context, tenantID, subject string) ([]store.UserIdentityRow, error)
}

// GitAuthor is the operator's git.author policy (RFC ID part A), shared by
// the Git tool and the Workspace tool. Nil, or mode operator, commits as
// before: the operator's identity, or the agent's, as author and committer.
type GitAuthor struct {
	// Config is git.author, resolved.
	Config config.GitAuthorConfig
	// Directory is late-bound with the store; nil reads no row, and the
	// person is named by the fallbacks alone.
	Directory GitAuthorDirectory
}

// identity is who a commit is by. committer is today's signature
// (commitSignature). In mode user, for a run that acts for a user and may use
// that user's scope, author is the person and person is true; otherwise
// author is committer. Never the model's choice.
func (a *GitAuthor) identity(ctx context.Context, opName, opEmail string) (author, committer gitrepo.Signature, person bool) {
	committer = commitSignature(ctx, opName, opEmail)
	if a == nil || a.Config.Mode != config.GitAuthorModeUser {
		return committer, committer, false
	}
	ri := tools.RunIdentity(ctx)
	// A run that may not use its user's scope (a channel-hook run, one
	// started by someone acting for another user, one steered by someone
	// other than its user) does not commit as that user either.
	if ri.UserID == "" || ri.NoUserScope() {
		return committer, committer, false
	}
	name, email := a.person(ctx, ri.TenantID, ri.UserID)
	return gitrepo.Signature{Name: name, Email: email, When: committer.When}, committer, true
}

// person is the name and address a commit names the user by. The name is
// the user row's display name, else the subject. The address is the one on
// the most recently used sign-in identity whose gate reports it verified,
// among the gates git.author.email_gates trusts; else
// <subject>@users.<domain>. A store fault is logged and falls back: the
// fallback names the person without an address nobody verified, so a
// directory read never decides more than which honest name is used.
func (a *GitAuthor) person(ctx context.Context, tenant, subject string) (name, email string) {
	name = gitHeaderSafe(subject)
	if name == "" {
		name = gitEmailLocal(subject)
	}
	email = gitEmailLocal(subject) + "@users." + a.Config.Domain
	if a.Directory == nil {
		return name, email
	}
	row, err := a.Directory.UserGet(ctx, tenant, subject)
	switch {
	case err == nil:
		if n := gitHeaderSafe(row.DisplayName); n != "" {
			name = n
		}
	case !isNotFound(err):
		slog.WarnContext(ctx, "git: reading the commit author's user row failed", "tenant", tenant, "subject", subject, "err", err)
	}
	ids, err := a.Directory.UserIdentityListSubject(ctx, tenant, subject)
	if err != nil {
		slog.WarnContext(ctx, "git: reading the commit author's sign-in identities failed", "tenant", tenant, "subject", subject, "err", err)
		return name, email
	}
	var best *store.UserIdentityRow
	for i := range ids {
		id := &ids[i]
		if !id.EmailVerified || !gitAddressUsable(id.Email) {
			continue
		}
		if a.Config.EmailGates != nil && !slices.Contains(a.Config.EmailGates, id.Gate) {
			continue
		}
		// Most recently used first; a tie goes to the gate name, so the
		// choice does not depend on the order the store returns.
		if best == nil || id.LastLoginAt.After(best.LastLoginAt) ||
			id.LastLoginAt.Equal(best.LastLoginAt) && id.Gate < best.Gate {
			best = id
		}
	}
	if best != nil {
		email = best.Email
	}
	return name, email
}

// gitHeaderSafe is s with the characters a commit header cannot carry (<, >,
// line breaks, NUL) dropped and its spaces trimmed.
func gitHeaderSafe(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch r {
		case '<', '>', '\n', '\r', 0:
			return -1
		}
		return r
	}, s))
}

// gitAddressUsable reports whether s can stand as a commit's address: one
// @ with text on both sides, and nothing a commit header cannot carry.
func gitAddressUsable(s string) bool {
	at := strings.IndexByte(s, '@')
	return at > 0 && at < len(s)-1 && strings.Count(s, "@") == 1 && !strings.ContainsAny(s, "<> \t\n\r\x00")
}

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
