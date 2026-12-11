package main

import (
	"context"
	"log/slog"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// warnReservedSubjects names each live operator token and each live user
// whose subject starts with "_", the prefix reserved for the runtime's own
// names. A mint and a user create refuse such a subject now; one stored
// before that keeps working, so the boot says which ones to replace. A store
// that cannot answer is only logged: the warning is advice, and the tokens
// and users work either way.
//
// Assumed: reading every user row once at boot is cheap next to the rest of
// the boot, as the user table holds people, not events.
func warnReservedSubjects(ctx context.Context, st store.Store, log *slog.Logger) {
	if st == nil {
		return
	}
	names, err := st.OperatorTokenDefListNames(ctx)
	if err != nil {
		log.WarnContext(ctx, "auth: listing operator tokens to check for reserved subjects failed", "err", err)
	}
	for _, nm := range names {
		if nm.HasCurrent && auth.IsReservedSubject(nm.Subject) {
			log.WarnContext(ctx, "auth: a live operator token has a subject reserved for the runtime's own names; mint a replacement with another subject and retire it",
				"def_id", nm.CurrentDefID, "name", nm.Name, "tenant", nm.TenantID, "subject", nm.Subject)
		}
	}
	users, err := st.UserList(ctx, "")
	if err != nil {
		log.WarnContext(ctx, "auth: listing users to check for reserved subjects failed", "err", err)
	}
	for _, u := range users {
		if u.ErasedAt.IsZero() && u.Status != "disabled" && auth.IsReservedSubject(u.Subject) {
			log.WarnContext(ctx, "auth: a live user has an id reserved for the runtime's own names; no new token can be minted for it",
				"tenant", u.TenantID, "subject", u.Subject, "status", u.Status)
		}
	}
}
