package main

import (
	"context"
	"log/slog"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// warnReservedTokenSubjects names each live operator token whose subject
// starts with "_", the prefix reserved for the runtime's own names. A mint
// refuses such a subject now; a token minted before that keeps working, so
// the boot says which ones to replace. A store that cannot answer is only
// logged: the warning is advice, and the tokens work either way.
func warnReservedTokenSubjects(ctx context.Context, st store.Store, log *slog.Logger) {
	if st == nil {
		return
	}
	names, err := st.OperatorTokenDefListNames(ctx)
	if err != nil {
		log.WarnContext(ctx, "auth: listing operator tokens to check for reserved subjects failed", "err", err)
		return
	}
	for _, nm := range names {
		if nm.HasCurrent && auth.IsReservedSubject(nm.Subject) {
			log.WarnContext(ctx, "auth: a live operator token has a subject reserved for the runtime's own names; mint a replacement with another subject and retire it",
				"def_id", nm.CurrentDefID, "name", nm.Name, "tenant", nm.TenantID, "subject", nm.Subject)
		}
	}
}
