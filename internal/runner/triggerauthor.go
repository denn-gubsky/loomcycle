package runner

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// TriggerAuthorCheck reports why the account of a schedule's or a webhook's
// recorded author (acl_owner) can no longer start anything — "user disabled",
// "user deleted", … — or "" while it can. A trigger asks it before each fire,
// whatever the fire delivers: the run's own user, which a run checks for
// itself, may be somebody else or nobody.
//
// Everyone the author is held to (SubjectRef.HeldTo) is asked about too.
//
// It is about the account, not the token: a definition outlives the token
// that wrote it (RFC HO D7). An author with no user record (an operator's or
// an admin's token, a principal declared in config) has no account to end and
// is never refused. An error means the account could not be read, and the
// caller fires nothing.
type TriggerAuthorCheck func(ctx context.Context, author *authz.SubjectRef) (removed string, err error)
