// schedules_admin.go — v1.x RFC E /ui/schedules backend support.
// Two read-only endpoints that drive the Web UI's schedules tab:
//
//	GET /v1/_schedules/list-all          — merged yaml + substrate list
//	GET /v1/_schedules/{def_id}/state    — per-def runtime state row
//
// Mirrors the v0.9.x /v1/_library/* shape — same merged-envelope
// pattern (one entry per name with `source: static|dynamic|both`).
// The substrate-write endpoint POST /v1/_scheduledef shipped earlier
// covers create/fork/get/list/retire ops directly; these new
// endpoints just provide the UI's enumeration + state queries.
//
// Read-only + bearer-authed via the same authMiddleware that wraps
// every /v1/_* endpoint.
package http

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// scheduleDefTenantVisible reports whether the caller may act on the schedule
// def_id (RFC AS). Admin / legacy / open → always. A substrate:tenant principal
// → only if the def belongs to its tenant. A static yaml schedule has no
// ScheduleDef row, so ScheduleDefGet returns ErrNotFound → a tenant gets false
// (operator-global crons stay admin-managed). The per-def handlers surface a
// false as an opaque 404, indistinguishable from an unknown or cross-tenant
// def_id (no existence oracle).
//
// A member (auth.OwnRowsOnly) reaches only the schedules whose runs execute as
// itself: running one now, pausing or resuming it acts on runs that are some
// other user's conversation (or a tenant-level one) otherwise.
func (s *Server) scheduleDefTenantVisible(ctx context.Context, defID string) bool {
	tenantID, all := s.principalTenantScope(ctx, "")
	if all {
		return true
	}
	if s.store == nil {
		return false
	}
	row, err := s.store.ScheduleDefGet(ctx, defID)
	if err != nil || row.TenantID != tenantID {
		return false
	}
	p, ok := auth.PrincipalFromContext(ctx)
	if !auth.OwnRowsOnly(p, ok) {
		return true
	}
	var def struct {
		UserID string `json:"user_id"`
	}
	if err := json.Unmarshal(row.Definition, &def); err != nil {
		return false
	}
	return auth.OwnedRowVisible(p, ok, row.TenantID, def.UserID)
}

// refuseWithoutRunsCreate answers 403 and reports true when the caller's token
// may not start runs. The member path admits a member to the schedule controls
// whatever scopes its token holds, and run-now and resume make a schedule
// fire, so they need the scope POST /v1/runs needs. No principal is open mode.
func refuseWithoutRunsCreate(w http.ResponseWriter, r *http.Request, what string) bool {
	p, ok := auth.PrincipalFromContext(r.Context())
	if !ok || auth.HasScope(p.Scopes, auth.ScopeRunsCreate) {
		return false
	}
	writeScopeError(w, auth.ScopeRunsCreate, "insufficient scope: "+what+" requires "+auth.ScopeRunsCreate)
	return true
}

// ScheduleListEntry is one row in the /ui/schedules list. Mirrors
// LibraryEntry's shape so the UI can reuse rendering logic. Static
// entries inline the yaml-side ScheduledRun definition for inline
// display; dynamic entries omit it (clients fetch via
// POST /v1/_scheduledef {op:"get",def_id} when the user expands the
// row).
type ScheduleListEntry struct {
	Name          string `json:"name"`
	Source        string `json:"source"` // "static-only" | "dynamic-only" | "both"
	InStatic      bool   `json:"in_static"`
	InSubstrate   bool   `json:"in_substrate"`
	VersionCount  int    `json:"version_count,omitempty"`
	ActiveDefID   string `json:"active_def_id,omitempty"`
	LatestVersion int    `json:"latest_version,omitempty"`
	// LastUpdated is a pointer so a static-only entry (no substrate
	// version) omits it rather than sending year 1.
	LastUpdated      *time.Time      `json:"last_updated,omitempty"`
	StaticDefinition json.RawMessage `json:"static_definition,omitempty"`
	// ACLOwner is the active version's recorded owner: whose (tenant,
	// subject) rules narrow each fire, and token_retired when the token that
	// wrote it no longer authenticates (RFC HO D7). Absent on a static-only
	// entry, one with no active version, and one written with no owner.
	ACLOwner *builtin.ScheduleOwnerView `json:"acl_owner,omitempty"`
}

type schedulesListResponse struct {
	Entries []ScheduleListEntry `json:"entries"`
}

// handleListSchedules serves GET /v1/_schedules/list-all.
//
// RFC AS: tenant-scoped. A substrate:tenant principal sees only the schedules
// IT authored (its own tenant's substrate rows); admin / legacy / open see all
// (honoring the ?tenant= focus). Operator-global static yaml schedules are
// operator automation (global crons), NOT a tenant's primitives, so they stay
// in the all-tenants (admin) view only — a tenant can't manage them anyway (the
// per-def ops below opaque-404 a static for a tenant).
func (s *Server) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	tenantID, all := s.principalTenantScope(r.Context(), r.URL.Query().Get("tenant"))

	subRows := map[string]store.ScheduleDefNameSummary{}
	if s.store != nil {
		rows, err := s.store.ScheduleDefListNames(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
			return
		}
		for _, row := range rows {
			if !all && row.TenantID != tenantID {
				continue
			}
			subRows[row.Name] = row
		}
	}

	entries := make([]ScheduleListEntry, 0, len(s.cfg().ScheduledRuns)+len(subRows))
	seen := map[string]struct{}{}

	for name, sr := range s.cfg().ScheduledRuns {
		if !all {
			continue
		}
		entry := ScheduleListEntry{
			Name:             name,
			InStatic:         true,
			StaticDefinition: marshalStaticScheduledRun(sr),
		}
		if sub, ok := subRows[name]; ok {
			entry.InSubstrate = true
			entry.VersionCount = sub.VersionCount
			entry.ActiveDefID = sub.ActiveDefID
			entry.LatestVersion = sub.LatestVersion
			entry.LastUpdated = optTime(sub.LastUpdated)
		}
		entry.Source = deriveSource(entry.InStatic, entry.InSubstrate)
		entries = append(entries, entry)
		seen[name] = struct{}{}
	}
	for name, sub := range subRows {
		if _, ok := seen[name]; ok {
			continue
		}
		entries = append(entries, ScheduleListEntry{
			Name:          name,
			Source:        deriveSource(false, true),
			InSubstrate:   true,
			VersionCount:  sub.VersionCount,
			ActiveDefID:   sub.ActiveDefID,
			LatestVersion: sub.LatestVersion,
			LastUpdated:   optTime(sub.LastUpdated),
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	s.addScheduleOwners(r.Context(), entries)
	writeJSONOK(w, schedulesListResponse{Entries: entries})
}

// addScheduleOwners sets each entry's acl_owner from its active version, in
// two store reads whatever the list's length: the active defs, then their
// owners' tokens. A failed read leaves the owners out (or token_retired out)
// and is logged: the list is still served.
//
// A token's status is reported for an owner of another tenant only to a
// caller who sees every tenant (asked with no ?tenant= focus, which narrows
// the rows, not the caller's authority).
func (s *Server) addScheduleOwners(ctx context.Context, entries []ScheduleListEntry) {
	if s.store == nil {
		return
	}
	_, all := s.principalTenantScope(ctx, "")
	var ids []string
	for _, e := range entries {
		if e.ActiveDefID != "" {
			ids = append(ids, e.ActiveDefID)
		}
	}
	if len(ids) == 0 {
		return
	}
	rows, err := s.store.ScheduleDefGetMany(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "schedules list: active def read failed", "err", err)
		return
	}
	owners, err := builtin.ScheduleOwners(ctx, s.store, rows, all, time.Now())
	if err != nil {
		slog.WarnContext(ctx, "schedules list: owner token lookup failed", "err", err)
	}
	// A member learns that a colleague's schedule exists, not whose it is.
	p, hasPrincipal := auth.PrincipalFromContext(ctx)
	ownOnly := auth.OwnRowsOnly(p, hasPrincipal)
	for i := range entries {
		if o, ok := owners[entries[i].ActiveDefID]; ok && (!ownOnly || (o.TenantID == p.TenantID && o.Subject == p.Subject)) {
			entries[i].ACLOwner = &o
		}
	}
}

// ScheduleStateView is the wire shape for GET .../state. Bearers +
// any other sensitive substrate-stored fields stay on the substrate
// path (POST /v1/_scheduledef {op:"get"}); this endpoint only
// surfaces runtime telemetry (last/next + status + error).
type ScheduleStateView struct {
	// LastRunAt and PausedUntil are pointers for the same reason as the
	// instants below: omitempty never omits a time.Time, so an unset one
	// went out as year 1 and a presence check read it as "has run" /
	// "paused". NextRunAt stays a value — a seeded def always has one.
	DefID       string     `json:"def_id"`
	LastRunAt   *time.Time `json:"last_run_at,omitempty"`
	LastRunID   string     `json:"last_run_id,omitempty"`
	LastStatus  string     `json:"last_status,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	NextRunAt   time.Time  `json:"next_run_at"`
	PausedUntil *time.Time `json:"paused_until,omitempty"`

	// RFC DZ: the slot claims, and what the schedule is running. FireCount
	// counts toward max_fires. SlotAt/ClaimedBy/ClaimedAt are the last
	// claim; FinishedAt when its last tracked run was finished. CatchUpUntil
	// is set while a catch_up_max backlog drains; MissedSlots is what the
	// last outage dropped. ActiveRuns is every started, unfinished run —
	// empty, never absent.
	// The instants are pointers so an unset one is absent rather than
	// year 1: a UI reads catch_up_until's presence as "a backlog drains".
	FireCount    int                       `json:"fire_count"`
	SlotAt       *time.Time                `json:"slot_at,omitempty"`
	ClaimedBy    string                    `json:"claimed_by,omitempty"`
	ClaimedAt    *time.Time                `json:"claimed_at,omitempty"`
	FinishedAt   *time.Time                `json:"finished_at,omitempty"`
	CatchUpUntil *time.Time                `json:"catch_up_until,omitempty"`
	MissedSlots  int                       `json:"missed_slots,omitempty"`
	ActiveRuns   []store.ScheduleActiveRun `json:"active_runs"`
}

// optTime is t, or nil for the zero time.
func optTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// handleGetScheduleState serves GET /v1/_schedules/{def_id}/state.
func (s *Server) handleGetScheduleState(w http.ResponseWriter, r *http.Request) {
	defID := r.PathValue("def_id")
	if defID == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_def_id", "def_id path param required")
		return
	}
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable", "no store configured")
		return
	}
	if !s.scheduleDefTenantVisible(r.Context(), defID) {
		writeJSONError(w, http.StatusNotFound, "not_found", "no run-state row for def_id")
		return
	}
	row, err := s.store.ScheduleRunStateGet(r.Context(), defID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			writeJSONError(w, http.StatusNotFound, "not_found", "no run-state row for def_id")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	active, err := s.store.ScheduleActiveRunsList(r.Context(), defID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	if active == nil {
		active = []store.ScheduleActiveRun{}
	}
	writeJSONOK(w, ScheduleStateView{
		DefID:        row.DefID,
		LastRunAt:    optTime(row.LastRunAt),
		LastRunID:    row.LastRunID,
		LastStatus:   row.LastStatus,
		LastError:    row.LastError,
		NextRunAt:    row.NextRunAt,
		PausedUntil:  optTime(row.PausedUntil),
		FireCount:    row.FireCount,
		SlotAt:       optTime(row.SlotAt),
		ClaimedBy:    row.ClaimedBy,
		ClaimedAt:    optTime(row.ClaimedAt),
		FinishedAt:   optTime(row.FinishedAt),
		CatchUpUntil: optTime(row.CatchUpUntil),
		MissedSlots:  row.MissedSlots,
		ActiveRuns:   active,
	})
}

// marshalStaticScheduledRun renders the yaml-side `config.ScheduledRun`
// for inline display in the UI's detail pane. Returns `null` JSON on
// marshal failure (which should never happen for a struct with simple
// fields).
func marshalStaticScheduledRun(sr config.ScheduledRun) json.RawMessage {
	b, err := json.Marshal(sr)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

// handleScheduleRunNow serves POST /v1/_schedules/{def_id}/run-now.
// Forces an immediate fire by setting next_run_at just into the past —
// the sweeper picks it up on the next tick. The fire claims that slot,
// which moves next_run_at on to the schedule's next regular time, so a
// forced run doesn't skip the schedule's cadence going forward. A run
// already in progress does not undo it: recording an outcome never
// touches next_run_at.
func (s *Server) handleScheduleRunNow(w http.ResponseWriter, r *http.Request) {
	if refuseWithoutRunsCreate(w, r, "schedule run-now") {
		return
	}
	defID := r.PathValue("def_id")
	if defID == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_def_id", "def_id path param required")
		return
	}
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable", "no store configured")
		return
	}
	if !s.scheduleDefTenantVisible(r.Context(), defID) {
		writeJSONError(w, http.StatusNotFound, "not_found", "no run-state row for def_id (def may not be promoted, or has been retired)")
		return
	}
	// Pre-flight existence check so unknown def_ids return 404 instead
	// of the FK-constraint-violation 500 the bare upsert would produce.
	// Matches the 404 shape of pause/resume. The state-row check is
	// cheap (single indexed lookup) and covers the realistic cases:
	// either the def has a state row (active schedule, fire allowed),
	// or it doesn't (not yet promoted, retired-and-cascade-deleted,
	// or never existed).
	if _, err := s.store.ScheduleRunStateGet(r.Context(), defID); err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			writeJSONError(w, http.StatusNotFound, "not_found", "no run-state row for def_id (def may not be promoted, or has been retired)")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	if err := s.store.ScheduleRunStateSeed(r.Context(), defID, time.Now().Add(-1*time.Second)); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	writeJSONOK(w, map[string]any{"def_id": defID, "scheduled": "next-tick"})
}

// handleSchedulePause serves POST /v1/_schedules/{def_id}/pause.
// Sets paused_until to a far-future time (year 9999) so the sweeper's
// `paused_until IS NULL OR paused_until <= now` filter drops the row
// indefinitely. Resume clears the field; admin-driven pause is
// distinct from the runtime-wide PauseManager (which gates the sweeper
// as a whole).
func (s *Server) handleSchedulePause(w http.ResponseWriter, r *http.Request) {
	defID := r.PathValue("def_id")
	if defID == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_def_id", "def_id path param required")
		return
	}
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable", "no store configured")
		return
	}
	if !s.scheduleDefTenantVisible(r.Context(), defID) {
		writeJSONError(w, http.StatusNotFound, "not_found", "no run-state row for def_id")
		return
	}
	// "Indefinite pause" — 100 years from now. Year 9999 would
	// overflow SQLite's int64-nanosecond timestamp storage; 100 years
	// is safely under int64.MaxInt64 nanos (~2262-04-11) and matches
	// the "effectively forever from an operator perspective" intent.
	// Resume clears the field entirely (zero time → NULL).
	farFuture := time.Now().Add(100 * 365 * 24 * time.Hour)
	if err := s.store.ScheduleRunStatePause(r.Context(), defID, farFuture); err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			writeJSONError(w, http.StatusNotFound, "not_found", "no run-state row for def_id")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	writeJSONOK(w, map[string]any{"def_id": defID, "paused": true})
}

// handleScheduleResume serves POST /v1/_schedules/{def_id}/resume.
// Clears paused_until (passes zero time, which the store treats as
// NULL) so the sweeper considers this def due-eligible again.
func (s *Server) handleScheduleResume(w http.ResponseWriter, r *http.Request) {
	if refuseWithoutRunsCreate(w, r, "schedule resume") {
		return
	}
	defID := r.PathValue("def_id")
	if defID == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_def_id", "def_id path param required")
		return
	}
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable", "no store configured")
		return
	}
	if !s.scheduleDefTenantVisible(r.Context(), defID) {
		writeJSONError(w, http.StatusNotFound, "not_found", "no run-state row for def_id")
		return
	}
	if err := s.store.ScheduleRunStatePause(r.Context(), defID, time.Time{}); err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			writeJSONError(w, http.StatusNotFound, "not_found", "no run-state row for def_id")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	writeJSONOK(w, map[string]any{"def_id": defID, "paused": false})
}
