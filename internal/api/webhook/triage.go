package webhook

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// MountAdmin registers the WH-5b triage routes WRAPPED in adminAuth. Unlike
// Mount (the unauthed receiver POST, which does its own per-WebhookDef auth),
// these endpoints expose operator-only introspection and MUST sit behind the
// global LOOMCYCLE_AUTH_TOKEN bearer — they reveal which deliveries arrived
// and let an operator dry-run a signature, so they are never attacker-facing.
//
// adminAuth is the same recovery+bearer wrapper the HTTP server hands the
// A2A extraMux hook, so these routes get the identical posture as the other
// /v1/_* admin endpoints.
func (rec *Receiver) MountAdmin(reg Registrar, adminAuth func(http.Handler) http.Handler) {
	reg.Handle("GET /v1/_webhooks/{name}/recent-deliveries",
		adminAuth(http.HandlerFunc(rec.handleRecentDeliveries)))
	reg.Handle("POST /v1/_webhooks/{name}/test",
		adminAuth(http.HandlerFunc(rec.handleTest)))
	reg.Handle("GET /v1/_webhooks/{name}/delivery-counts",
		adminAuth(http.HandlerFunc(rec.handleDeliveryCounts)))
}

// handleDeliveryCounts returns how the deliveries to a webhook ended, by
// outcome, summed over every replica and since it was first counted (RFC EK
// §9) — the durable sibling of recent-deliveries, which is this replica's
// last few only. The webhook is the one triageTenant resolves. Up to
// CountFlushInterval behind. 404 for a webhook that does not resolve; a
// resolved one never counted answers zeros.
func (rec *Receiver) handleDeliveryCounts(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	_, owner, ok := lookup.ResolveWebhook(r.Context(), rec.store, rec.cfg, triageTenant(r), name)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown_webhook", "")
		return
	}
	if rec.counts == nil {
		writeError(w, http.StatusServiceUnavailable, "counts_unavailable", "")
		return
	}
	rows, err := rec.counts.WebhookCounts(r.Context(), owner.TenantID, name, owner.Static)
	if err != nil {
		rec.logger.Warn("webhook: reading delivery counts", "webhook", name, "err", err)
		writeError(w, http.StatusInternalServerError, "counts_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"webhook_name": name,
		"deliveries":   store.SummarizeWebhookCounts(rows),
	})
}

// triageTenant is the tenant a triage request resolves its webhook under: the
// ?tenant= focus, or else the caller's own tenant. With the focus the webhook
// is the def POST /v1/_webhooks/{tenant}/{name} resolves to.
//
// Both triage routes are substrate:admin-gated by the HTTP server's /v1/_*
// catch-all, so every caller that reaches here is an admin, the legacy
// bearer, or open mode (no principal), and each of those may focus any
// tenant. The focus is still ignored from anyone else, so widening that gate
// later cannot turn it into a cross-tenant read.
func triageTenant(r *http.Request) string {
	p, hasPrincipal := auth.PrincipalFromContext(r.Context())
	if q := r.URL.Query().Get("tenant"); q != "" {
		if !hasPrincipal || p.Legacy || auth.HasScope(p.Scopes, auth.ScopeAdmin) {
			return q
		}
	}
	return p.TenantID // "" when there is no principal
}

// handleRecentDeliveries returns the recorded triage entries for a webhook,
// newest-first, capped at min(limit, recentBufferCap, ring length). The
// webhook is the one triageTenant resolves; the ring is keyed the same way as
// the rate-limit bucket (webhookKey), so two tenants' same-named webhooks have
// separate lists.
//
// 404 when the def does not resolve or has never been invoked (so a typo is
// distinguishable from a quiet-but-real webhook). The entries carry ONLY
// non-sensitive fields (delivery id, verdict, received_at, run id) — no
// credentials, no payloads.
func (rec *Receiver) handleRecentDeliveries(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	_, owner, ok := lookup.ResolveWebhook(r.Context(), rec.store, rec.cfg, triageTenant(r), name)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown_webhook", "")
		return
	}

	limit := recentBufferCap
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > recentBufferCap {
		limit = recentBufferCap
	}

	entries, ok := rec.recentSnapshot(webhookKey(owner, name), limit)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown_webhook", "")
		return
	}
	if entries == nil {
		entries = []deliveryRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"webhook_name": name,
		"deliveries":   entries,
	})
}

// testResult is the dry-run validator response. It NEVER carries credential
// values — only the resolved credential KEY names — so an operator can
// confirm a payload_mapping wires the right keys without leaking the secrets
// the run would receive.
type testResult struct {
	WouldAccept     bool            `json:"would_accept"`
	Verdict         string          `json:"verdict"`
	RunInputPreview runInputPreview `json:"run_input_preview"`
	// Filter is the index of the filter a filtered delivery missed.
	Filter *int `json:"filter,omitempty"`
}

// runInputPreview is the non-sensitive projection of the RunInput a real
// delivery would build. CredentialKeys lists the credential map's KEYS only.
type runInputPreview struct {
	Agent          string   `json:"agent"`
	UserID         string   `json:"user_id"`
	Goal           string   `json:"goal"`
	CredentialKeys []string `json:"credential_keys"`
	// Team and Vars preview a delivery=team webhook: the team a delivery
	// would start, and the variable values its `vars` paths projected from
	// the posted body. Absent for the other deliveries.
	Team string            `json:"team,omitempty"`
	Vars map[string]string `json:"vars,omitempty"`
}

// handleTest is the admin dry-run validator. It verifies the signature and
// runs the payload projection against the posted body+headers, then returns
// whether a real delivery WOULD be accepted plus a non-sensitive preview of
// the RunInput. It creates NO run, publishes NO channel message, records NO
// dedup entry, consumes NO rate-limit token, and adds NO triage record. Its one
// trace is that a secret that does not verify counts as a failed delivery's
// does (verifylimit.go): the answer says whether it was right.
//
// Credentials are NEVER returned (only their key names). The goal IS returned
// because it is the operator-projected field the dry-run is meant to confirm;
// it is the same value a delivery would put in the run prompt.
func (rec *Receiver) handleTest(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	// The same def recent-deliveries lists, so an admin dry-runs a
	// tenant-owned webhook with the same ?tenant= focus.
	wd, owner, ok := lookup.ResolveWebhook(r.Context(), rec.store, rec.cfg, triageTenant(r), name)
	if !ok || wd.Inert() {
		// Same 404 posture as the receiver: an unknown or inert webhook is not
		// addressable for a dry-run either, so the dry-run never reports
		// would_accept for a def a real delivery would refuse.
		writeError(w, http.StatusNotFound, "unknown_webhook", "")
		return
	}
	wd = wd.WithProviderDefaults() // as the receiver applies it
	ctx := rec.withClient(r)
	from := deliveryFrom(ctx, r, webhookKey(owner, name))
	if wd.Auth.Header == "" && strings.EqualFold(strings.TrimSpace(wd.Auth.Kind), "bearer") {
		// What is compared is then Authorization, which here holds the caller's own
		// API token: a right credential of another kind, so not a failure to count
		// or report. It is no way to guess either, as only a valid token gets here.
		from.Source = ""
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, rec.bodyLimit(wd)))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_body", "")
		return
	}

	// 1. Authenticate (no token consumed, no dedup recorded). Mirror the
	//    receive path: auth.kind=none skips verification only when the operator
	//    opted in, otherwise the dry-run reports the same refusal a delivery
	//    would get. Map failures to the same verdict labels the receive path uses.
	if strings.EqualFold(strings.TrimSpace(wd.Auth.Kind), "none") {
		if !rec.allowUnauthenticated {
			writeJSON(w, http.StatusOK, testResult{
				WouldAccept:     false,
				Verdict:         verdictUnresolved,
				RunInputPreview: runInputPreview{},
			})
			return
		}
		// none + opted in → fall through to projection (would accept).
	} else if _, paused, verr := rec.verify(ctx, wd.Auth, owner.Static, owner.TenantID, body, r.Header.Get, from); verr != nil {
		verdict := verdictRejectedSig
		var ae *authError
		if errors.As(verr, &ae) && ae.verdict == verdictUnresolved {
			verdict = verdictUnresolved
		} else if paused > 0 {
			writeRefused(w, paused)
			return
		} else if errors.Is(verr, errPausedUnchecked) {
			verdict = verdictRejectedPaused
		} else if errors.Is(verr, errSenderGone) {
			verdict = verdictClientGone
		}
		// A bad signature short-circuits: no projection preview (the body is
		// unauthenticated). would_accept=false, empty preview.
		writeJSON(w, http.StatusOK, testResult{
			WouldAccept:     false,
			Verdict:         verdict,
			RunInputPreview: runInputPreview{},
		})
		return
	}

	// 1b. The event check and the filters the receiver applies next: a
	//     ping, an event not listed, a body without the event's shape or
	//     one a filter misses starts nothing.
	dbody := &deliveryBody{raw: body}
	if o := screenDelivery(wd, r.Header, dbody); !o.proceed {
		res := testResult{WouldAccept: false, Verdict: o.verdict, RunInputPreview: runInputPreview{}}
		if o.verdict == verdictFiltered {
			res.Filter = &o.filter
		}
		writeJSON(w, http.StatusOK, res)
		return
	}

	// 1c. A dedup_key the body cannot fill refuses the delivery. Whether the
	//     event is already held is not asked: a dry-run claims nothing.
	if len(wd.DedupKey) > 0 {
		_, missing, derr := dedupFieldsID(wd.DedupKey, body)
		if derr != nil || missing >= 0 {
			verdict := verdictRejectedDedupKey
			if derr != nil {
				verdict = "rejected_mapping"
			}
			writeJSON(w, http.StatusOK, testResult{WouldAccept: false, Verdict: verdict, RunInputPreview: runInputPreview{}})
			return
		}
	}

	// 2. Project the payload (same allowlisted mapping the receive path uses).
	proj, perr := projectDecoded(wd.PayloadMapping, dbody)
	if _, bad := payloadCredentialRef(proj.Fields); perr != nil || bad {
		writeJSON(w, http.StatusOK, testResult{
			WouldAccept:     false,
			Verdict:         "rejected_mapping",
			RunInputPreview: runInputPreview{},
		})
		return
	}

	// The author whose ended account would refuse a real delivery.
	if verdict, _ := rec.authorRefusal(r.Context(), wd); verdict != "" {
		writeJSON(w, http.StatusOK, testResult{WouldAccept: false, Verdict: verdict, RunInputPreview: runInputPreview{}})
		return
	}

	// The user a real delivery would be refused for (require_known_user, act_as_user).
	if wd.ChecksUser() {
		if known, kerr := rec.knownUser(r.Context(), wd, proj.Fields["user_id"]); kerr != nil || !known {
			verdict := verdictRejectedUnknownUser
			if kerr != nil {
				verdict = verdictRejectedUserLookup
			}
			writeJSON(w, http.StatusOK, testResult{WouldAccept: false, Verdict: verdict, RunInputPreview: runInputPreview{}})
			return
		}
	}

	// A team delivery builds a walk, not a RunInput. The same builder the
	// receiver uses, so a value it would refuse is refused here — but whether
	// the team exists and declares these variables is known only to a real
	// start, which a dry-run must not make.
	if wd.Delivery == "team" {
		in, terr := buildTeamWalkInput(name, wd, proj, body)
		if terr != nil {
			verdict := "rejected_mapping"
			if errors.Is(terr, errTeamVarRefused) {
				verdict = verdictRejectedTeamStart
			}
			writeJSON(w, http.StatusOK, testResult{WouldAccept: false, Verdict: verdict, RunInputPreview: runInputPreview{}})
			return
		}
		writeJSON(w, http.StatusOK, testResult{
			WouldAccept: true,
			Verdict:     verdictAccepted,
			RunInputPreview: runInputPreview{
				UserID:         in.UserID,
				Goal:           in.Input,
				CredentialKeys: []string{},
				Team:           in.Team,
				Vars:           in.Vars,
			},
		})
		return
	}

	// 3. Build the RunInput preview (no run is created). We reuse buildRunInput
	//    so the preview matches exactly what a delivery would produce, then
	//    project ONLY the non-sensitive fields — credential VALUES are
	//    dropped, keys retained.
	in := buildRunInput(name, wd, proj, credentialEnv(wd, owner.Static, rec.credentialEnvList, rec.verificationEnvs), rec.getenv, rec.logger)
	keys := make([]string, 0, len(in.UserCredentials))
	for k := range in.UserCredentials {
		keys = append(keys, k)
	}

	writeJSON(w, http.StatusOK, testResult{
		WouldAccept: true,
		Verdict:     verdictAccepted,
		RunInputPreview: runInputPreview{
			Agent:  in.Agent,
			UserID: in.UserID,
			// Mirror what a real delivery sends: the mapped goal, or the raw
			// body when the def declares no `goal` target (F28).
			Goal:           effectiveGoal(wd, proj),
			CredentialKeys: keys,
		},
	})
}
