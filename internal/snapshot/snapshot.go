package snapshot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// DefaultMaxBytes caps the in-memory snapshot envelope size unless the
// request names its own cap (max_bytes). 512 MB is the Phase-1
// safety stance: Capture() loads the entire envelope into a Go []byte
// before writing to snapshots.json_content. For larger experiments,
// streaming export is a v0.9.x candidate (deferred per the RFC's
// "Out of scope" section).
const DefaultMaxBytes = 512 * 1024 * 1024

// ErrSnapshotTooLarge is returned by Capture when the serialised
// envelope exceeds CaptureOptions.MaxBytes. Operators get the
// size counted so far + cap so they can decide to raise the cap or
// scope the capture.
type ErrSnapshotTooLarge struct {
	SizeBytes int64
	MaxBytes  int64
	// AtLeast: the capture stopped reading once it passed the cap, so
	// SizeBytes is what it had counted, not the whole size.
	AtLeast bool
}

func (e *ErrSnapshotTooLarge) Error() string {
	size := "serialised size"
	if e.AtLeast {
		size = "serialised size of at least"
	}
	return fmt.Sprintf("snapshot: %s %d bytes exceeds cap %d bytes (pass a larger max_bytes on the request, --max-bytes on the CLI, or narrow the capture scope)",
		size, e.SizeBytes, e.MaxBytes)
}

// CaptureOptions controls what Capture() serialises and how big the
// resulting envelope can be.
type CaptureOptions struct {
	// Label is the operator-supplied free-text marker that lands in
	// snapshots.label. Optional. The HTTP handler passes through
	// whatever the operator sent in the request body.
	Label string

	// MaxBytes caps the serialised JSON size. 0 = use DefaultMaxBytes.
	// Capture returns *ErrSnapshotTooLarge when the envelope exceeds
	// the cap.
	MaxBytes int64

	// IncludeHistory toggles the optional interaction_history
	// section. False (default) keeps snapshots focused on
	// running-state — paused runs + their transcripts only. True
	// captures every event since IncludeHistorySince across every
	// session (large; operators only opt in for experiment
	// reproduction).
	IncludeHistory bool

	// IncludeHistorySince scopes the interaction_history section
	// when IncludeHistory is true. Zero time means "all history."
	IncludeHistorySince time.Time

	// Channels is the operator-yaml channel config from
	// cfg.Channels. The snapshot envelope embeds the configured
	// channel shape so a restore on a different machine can
	// reconcile against its own yaml. Pass nil if the operator yaml
	// declares no channels (the section emits an empty config slice).
	Channels []ChannelConfigEntry

	// SqlMem captures the RFC AA Phase-3e SQL Memory facet when non-nil. nil
	// (SQL Memory disabled) omits the section entirely — a pre-3e-identical
	// envelope. The HTTP/connector capture paths pass the runtime's
	// *sqlmem.Manager (a guarded nil-pointer is left nil — see the call sites).
	SqlMem SqlMemSnapshotter

	// SqlMemMaxScopeBytes caps a single SQL Memory scope's serialized dump
	// (Phase 3f.2). A scope over the cap is EXCLUDED from the snapshot and
	// recorded in the section's SkippedScopes (so one runaway scope can't sink
	// the whole capture or blow the envelope cap). 0 = no per-scope cap.
	SqlMemMaxScopeBytes int64

	// SurfaceMediaMaxBytes bounds the pinned pictures the parked surfaces
	// carry, all together (RFC IR §4.11,
	// workspace.surface.media.max_snapshot_mb). Those past it are named in
	// their surface's media_omitted and restore drawing missing. 0 = use
	// DefaultSurfaceMediaMaxBytes.
	SurfaceMediaMaxBytes int64
}

// DefaultSurfaceMediaMaxBytes is the parked surfaces' pinned pictures a
// capture carries when its options name no bound. The envelope is JSON, so
// the bytes travel as base64, a third larger: a capture holds them to 3/8 of
// its max bytes too, so they take at most half the envelope.
const DefaultSurfaceMediaMaxBytes = 128 << 20

// surfaceMediaBound is the media a capture carries: asked (0 for the
// default), held to 3/8 of the envelope's maxBytes.
func surfaceMediaBound(asked, maxBytes int64) int64 {
	if asked <= 0 {
		asked = DefaultSurfaceMediaMaxBytes
	}
	return min(asked, maxBytes/8*3)
}

// Capture reads every section the pause-resume-snapshot RFC defines
// and returns a serialised *store.SnapshotRow ready for SnapshotCreate.
// The envelope's JSON bytes are also returned alongside the row so
// callers (the HTTP export handler) can serve them without a re-Get.
//
// Capture is read-only with respect to the store. It does NOT modify
// any rows; concurrent agent activity continues unaffected. The
// snapshot represents the store's state at the read instant — there
// is no transactional snapshot isolation across sections (a row
// inserted between section reads will appear in one but not the
// other). Operators wanting strict point-in-time consistency should
// pause the runtime first (POST /v1/runtime/pause) before capturing.
//
// Returns *ErrSnapshotTooLarge when the serialised envelope exceeds
// opts.MaxBytes.
func Capture(ctx context.Context, s store.Store, opts CaptureOptions) (*store.SnapshotRow, []byte, error) {
	c, err := CaptureReport(ctx, s, opts)
	return c.Row, c.JSON, err
}

// Captured is what a capture produced: the row to persist, its envelope bytes,
// and the warnings the operator who captured should see at once.
type Captured struct {
	Row  *store.SnapshotRow
	JSON []byte
	// Warnings renders each capture finding by location, never by value. The
	// findings themselves travel in the envelope's capture_findings section.
	Warnings []string
}

// CaptureReport is Capture plus the capture's warnings. The transports call it
// so the capture response can carry them; Capture keeps its shape for the
// callers that need only the envelope.
func CaptureReport(ctx context.Context, s store.Store, opts CaptureOptions) (Captured, error) {
	row, jsonBytes, warnings, err := capture(ctx, s, opts)
	return Captured{Row: row, JSON: jsonBytes, Warnings: warnings}, err
}

func capture(ctx context.Context, s store.Store, opts CaptureOptions) (*store.SnapshotRow, []byte, []string, error) {
	if s == nil {
		return nil, nil, nil, errors.New("snapshot capture: nil store")
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	m := &sizeMeter{max: maxBytes, stop: stop}

	envelope := &Envelope{
		SchemaVersion: SchemaVersion,
		CreatedAt:     time.Now().UTC(),
	}

	// Section reads. Each helper translates the store-level types
	// into the snapshot-level JSON shape. Order matches the RFC's
	// section dependency walk so a future restore-in-the-same-call
	// path could write in this order naturally.
	//
	// A section read whole is counted once it is read (m.section), so the
	// capture goes past its cap by at most one of them; the tables that grow
	// with use are counted row by row (m handed to the helper).
	if err := m.section(captureUsers(ctx, s, &envelope.Sections.Users), &envelope.Sections.Users); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureTokenLimits(ctx, s, envelope.CreatedAt, &envelope.Sections.TokenLimits), &envelope.Sections.TokenLimits); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureWalkGroups(ctx, s, &envelope.Sections.WalkGroups), &envelope.Sections.WalkGroups); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureACL(ctx, s, &envelope.Sections.ACL), &envelope.Sections.ACL); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureOAuthCredentials(ctx, s, &envelope.Sections.OAuthCredentials), &envelope.Sections.OAuthCredentials); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureTenantTelemetry(ctx, s, &envelope.Sections.TenantTelemetry), &envelope.Sections.TenantTelemetry); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureModelConfig(ctx, s, &envelope.Sections.ModelConfig), &envelope.Sections.ModelConfig); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureDeployment(ctx, s, &envelope.Sections.Deployment), &envelope.Sections.Deployment); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureAgentDefs(ctx, s, &envelope.Sections.AgentDefs), &envelope.Sections.AgentDefs); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureAgentDefActive(ctx, s, &envelope.Sections.AgentDefActive), &envelope.Sections.AgentDefActive); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureSkillDefs(ctx, s, &envelope.Sections.SkillDefs), &envelope.Sections.SkillDefs); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureSkillDefActive(ctx, s, &envelope.Sections.SkillDefActive), &envelope.Sections.SkillDefActive); err != nil {
		return nil, nil, nil, err
	}
	var designs DesignSystemDefsSection
	var designActive DesignSystemDefActiveSection
	if err := captureDesignSystemDefs(ctx, s, &designs, &designActive); err != nil {
		return nil, nil, nil, err
	}
	if len(designs.Entries) > 0 {
		envelope.Sections.DesignSystemDefs, envelope.Sections.DesignSystemDefActive = &designs, &designActive
		if err := m.section(nil, &designs, &designActive); err != nil {
			return nil, nil, nil, err
		}
	}
	if err := m.section(captureTeamDefs(ctx, s, &envelope.Sections.TeamDefs), &envelope.Sections.TeamDefs); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureTeamDefActive(ctx, s, &envelope.Sections.TeamDefActive), &envelope.Sections.TeamDefActive); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureHookDefs(ctx, s, &envelope.Sections.HookDefs), &envelope.Sections.HookDefs); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureHookDefActive(ctx, s, &envelope.Sections.HookDefActive), &envelope.Sections.HookDefActive); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureMCPServerDefs(ctx, s, &envelope.Sections.MCPServerDefs), &envelope.Sections.MCPServerDefs); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureMCPServerDefActive(ctx, s, &envelope.Sections.MCPServerDefActive), &envelope.Sections.MCPServerDefActive); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureVolumeDefs(ctx, s, &envelope.Sections.VolumeDefs), &envelope.Sections.VolumeDefs); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureWorkspaces(ctx, s, &envelope.Sections.Workspaces, surfaceMediaBound(opts.SurfaceMediaMaxBytes, maxBytes)), &envelope.Sections.Workspaces); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureMemorySources(ctx, s, &envelope.Sections), &envelope.Sections.MemoryBackendDefs, &envelope.Sections.MemoryBackendDefActive,
		&envelope.Sections.DocSourceDefs, &envelope.Sections.DocSourceDefActive); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureA2A(ctx, s, &envelope.Sections), &envelope.Sections.A2AAgentDefs, &envelope.Sections.A2AAgentDefActive,
		&envelope.Sections.A2AServerCardDefs, &envelope.Sections.A2AServerCardDefActive); err != nil {
		return nil, nil, nil, err
	}
	// memory_pending is read BEFORE memory, always, paused or not. A pass that
	// acks a row between the two reads then leaves it in both — a duplicate
	// the target re-consolidates — where the other order would leave it in
	// neither. See memory_pending.go.
	if err := captureMemoryPending(ctx, s, m, &envelope.Sections.MemoryPending); err != nil {
		return nil, nil, nil, err
	}
	if err := captureMemory(ctx, s, m, &envelope.Sections.Memory); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureChannelDefs(ctx, s, &envelope.Sections.ChannelDefs), &envelope.Sections.ChannelDefs); err != nil {
		return nil, nil, nil, err
	}
	if err := captureChannels(ctx, s, m, opts.Channels, &envelope.Sections.Channels); err != nil {
		return nil, nil, nil, err
	}
	if err := m.section(captureWebhooks(ctx, s, &envelope.Sections.WebhookDefs, &envelope.Sections.WebhookDefActive), &envelope.Sections.WebhookDefs, &envelope.Sections.WebhookDefActive); err != nil {
		return nil, nil, nil, err
	}
	var outbound OutboundWebhookDefsSection
	var outboundActive OutboundWebhookDefActiveSection
	if err := captureOutboundWebhookDefs(ctx, s, &outbound, &outboundActive); err != nil {
		return nil, nil, nil, err
	}
	if len(outbound.Entries) > 0 {
		envelope.Sections.OutboundWebhookDefs, envelope.Sections.OutboundWebhookDefActive = &outbound, &outboundActive
		if err := m.section(nil, &outbound, &outboundActive); err != nil {
			return nil, nil, nil, err
		}
	}
	if err := m.section(captureSchedules(ctx, s, &envelope.Sections.ScheduleDefs, &envelope.Sections.ScheduleDefActive), &envelope.Sections.ScheduleDefs, &envelope.Sections.ScheduleDefActive); err != nil {
		return nil, nil, nil, err
	}
	if err := captureEvaluations(ctx, s, m, &envelope.Sections.Evaluations); err != nil {
		return nil, nil, nil, err
	}
	if err := capturePausedRuns(ctx, s, m, &envelope.Sections.PausedRuns); err != nil {
		return nil, nil, nil, err
	}
	if err := captureQueuedRuns(ctx, s, m, &envelope.Sections.QueuedRuns); err != nil {
		return nil, nil, nil, err
	}
	interruptFindings, err := pausedRunInterruptFindings(ctx, s, envelope.Sections.PausedRuns.Entries)
	if err != nil {
		return nil, nil, nil, err
	}
	if opts.IncludeHistory {
		hist := &InteractionHistorySection{
			Version: SectionVersion,
			SinceTs: opts.IncludeHistorySince,
		}
		if err := captureInteractionHistory(ctx, s, opts.IncludeHistorySince, hist); err != nil {
			return nil, nil, nil, err
		}
		envelope.Sections.InteractionHistory = hist
	}
	if opts.SqlMem != nil {
		sec, err := captureSqlMem(ctx, opts.SqlMem, m, opts.SqlMemMaxScopeBytes)
		if err != nil {
			return nil, nil, nil, err
		}
		envelope.Sections.SqlMem = sec
	}
	// dirents last, as they restore: a name read after the things it names is
	// at worst a name whose target the envelope lacks, which restore skips.
	if err := captureDirents(ctx, s, m, &envelope.Sections.Dirents); err != nil {
		return nil, nil, nil, err
	}

	// Findings are collected over what the envelope holds, after every
	// header-bearing section is read. One log line each, by location only.
	var warnings []string
	if findings := append(collectCaptureFindings(&envelope.Sections), interruptFindings...); len(findings) > 0 {
		envelope.Sections.CaptureFindings = &CaptureFindingsSection{Version: SectionVersion, Entries: findings}
		for _, f := range findings {
			w := f.Warning()
			warnings = append(warnings, w)
			slog.Warn("snapshot capture finding", "warning", w)
		}
	}

	// A scope left out, or part of one, is worth nothing as a backup, so whoever
	// captures hears of it now, not at the restore. It is no capture finding:
	// the section already records it, and a restore warns from there.
	if sec := envelope.Sections.SqlMem; sec != nil {
		for _, sk := range sec.SkippedScopes {
			w := fmt.Sprintf("sqlmem scope %s/%s/%s is NOT in this snapshot: %s", sk.Tenant, sk.Scope, sk.ScopeID, sk.why())
			warnings = append(warnings, w)
			slog.WarnContext(ctx, "snapshot capture left a SQL Memory scope out", "tenant", sk.Tenant, "scope", sk.Scope, "scope_id", sk.ScopeID, "reason", sk.why(), "bytes", sk.Bytes, "cap_bytes", opts.SqlMemMaxScopeBytes)
		}
		for _, sc := range sec.Scopes {
			if len(sc.LeftOut) > 0 {
				w := sc.leftOutWarning("captured without")
				warnings = append(warnings, w)
				slog.WarnContext(ctx, "snapshot capture left part of a SQL Memory scope out", "warning", w)
			}
		}
	}

	// A run without its events cannot be resumed, so whoever captures hears of
	// it while the source still has the run.
	for _, e := range envelope.Sections.PausedRuns.Entries {
		if e.TranscriptError != "" {
			w := fmt.Sprintf("paused run %s is in this snapshot without its transcript, so a restore of it cannot be resumed: %s", e.RunID, e.TranscriptError)
			warnings = append(warnings, w)
			slog.WarnContext(ctx, "snapshot capture could not read a paused run's transcript", "run_id", e.RunID, "tenant", e.TenantID, "err", e.TranscriptError)
		}
	}

	// Route through Export so the produced snapshot carries the additive
	// integrity checksum (exp7 I4) — Capture is the production path (HTTP
	// /v1/_snapshot + the connector), so stamping only in Export would leave
	// real snapshots unprotected.
	jsonBytes, err := Export(envelope)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("snapshot capture: %w", err)
	}
	if int64(len(jsonBytes)) > maxBytes {
		return nil, nil, nil, &ErrSnapshotTooLarge{
			SizeBytes: int64(len(jsonBytes)),
			MaxBytes:  maxBytes,
		}
	}

	row := &store.SnapshotRow{
		ID:            mintID(envelope.CreatedAt),
		CreatedAt:     envelope.CreatedAt,
		Label:         opts.Label,
		SchemaVersion: SchemaVersion,
		ByteSize:      int64(len(jsonBytes)),
		JSONContent:   jsonBytes,
	}
	return row, jsonBytes, warnings, nil
}

// mintID returns a snapshot id in the form "snap_<unix_ms>_<8hex>".
// Unix-ms prefix gives operators a sortable, human-readable handle
// in the list view; the random suffix collision-protects same-ms
// captures (rare but possible during scripted bulk captures).
func mintID(t time.Time) string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("snap_%d_%s", t.UnixMilli(), hex.EncodeToString(buf[:]))
}

// captureAgentDefs reads every agent_defs row and translates into
// the snapshot envelope shape.
func captureAgentDefs(ctx context.Context, s store.Store, out *AgentDefsSection) error {
	out.Version = SectionVersion
	rows, err := s.SnapshotReadAgentDefs(ctx)
	if err != nil {
		return fmt.Errorf("snapshot agent_defs: %w", err)
	}
	out.Entries = make([]AgentDefEntry, 0, len(rows))
	for _, r := range rows {
		out.Entries = append(out.Entries, AgentDefEntry{
			DefID:                  r.DefID,
			TenantID:               r.TenantID,
			Name:                   r.Name,
			Version:                r.Version,
			ParentDefID:            r.ParentDefID,
			Definition:             r.Definition,
			Description:            r.Description,
			CreatedAt:              r.CreatedAt,
			CreatedByAgentID:       r.CreatedByAgentID,
			CreatedByRunID:         r.CreatedByRunID,
			Retired:                r.Retired,
			BootstrappedFromStatic: r.BootstrappedFromStatic,
			ContentSHA256:          r.ContentSHA256,
			OperatorAuthored:       r.OperatorAuthored,
			CodeAuthorClass:        r.CodeAuthorClass,
		})
	}
	return nil
}

func captureAgentDefActive(ctx context.Context, s store.Store, out *AgentDefActiveSection) error {
	out.Version = SectionVersion
	rows, err := s.SnapshotReadAgentDefActive(ctx)
	if err != nil {
		return fmt.Errorf("snapshot agent_def_active: %w", err)
	}
	out.Entries = make([]AgentDefActiveEntry, 0, len(rows))
	for _, r := range rows {
		out.Entries = append(out.Entries, AgentDefActiveEntry{
			Name:              r.Name,
			TenantID:          r.TenantID,
			DefID:             r.DefID,
			PromotedAt:        r.PromotedAt,
			PromotedByAgentID: r.PromotedByAgentID,
			Promoter:          defPromoterEntry(r.Promoter),
		})
	}
	return nil
}

// captureSkillDefs mirrors captureAgentDefs against skill_defs.
func captureSkillDefs(ctx context.Context, s store.Store, out *SkillDefsSection) error {
	out.Version = SectionVersion
	rows, err := s.SnapshotReadSkillDefs(ctx)
	if err != nil {
		return fmt.Errorf("snapshot skill_defs: %w", err)
	}
	out.Entries = make([]SkillDefEntry, 0, len(rows))
	for _, r := range rows {
		out.Entries = append(out.Entries, SkillDefEntry{
			DefID:                  r.DefID,
			TenantID:               r.TenantID,
			Name:                   r.Name,
			Version:                r.Version,
			ParentDefID:            r.ParentDefID,
			Definition:             r.Definition,
			Description:            r.Description,
			CreatedAt:              r.CreatedAt,
			CreatedByAgentID:       r.CreatedByAgentID,
			CreatedByRunID:         r.CreatedByRunID,
			Retired:                r.Retired,
			BootstrappedFromStatic: r.BootstrappedFromStatic,
			ContentSHA256:          r.ContentSHA256,
		})
	}
	return nil
}

func captureSkillDefActive(ctx context.Context, s store.Store, out *SkillDefActiveSection) error {
	out.Version = SectionVersion
	rows, err := s.SnapshotReadSkillDefActive(ctx)
	if err != nil {
		return fmt.Errorf("snapshot skill_def_active: %w", err)
	}
	out.Entries = make([]SkillDefActiveEntry, 0, len(rows))
	for _, r := range rows {
		out.Entries = append(out.Entries, SkillDefActiveEntry{
			Name:              r.Name,
			TenantID:          r.TenantID,
			DefID:             r.DefID,
			PromotedAt:        r.PromotedAt,
			PromotedByAgentID: r.PromotedByAgentID,
			Promoter:          defPromoterEntry(r.Promoter),
		})
	}
	return nil
}

// captureTeamDefs mirrors captureSkillDefs against teamdefs.
func captureTeamDefs(ctx context.Context, s store.Store, out *TeamDefsSection) error {
	out.Version = SectionVersion
	rows, err := s.SnapshotReadTeamDefs(ctx)
	if err != nil {
		return fmt.Errorf("snapshot teamdefs: %w", err)
	}
	out.Entries = make([]TeamDefEntry, 0, len(rows))
	for _, r := range rows {
		out.Entries = append(out.Entries, TeamDefEntry{
			DefID:                  r.DefID,
			TenantID:               r.TenantID,
			Name:                   r.Name,
			Version:                r.Version,
			ParentDefID:            r.ParentDefID,
			Definition:             r.Definition,
			Description:            r.Description,
			CreatedAt:              r.CreatedAt,
			CreatedByAgentID:       r.CreatedByAgentID,
			CreatedByRunID:         r.CreatedByRunID,
			Retired:                r.Retired,
			BootstrappedFromStatic: r.BootstrappedFromStatic,
			ContentSHA256:          r.ContentSHA256,
			OperatorAuthored:       r.OperatorAuthored,
			CodeAuthorClass:        r.CodeAuthorClass,
		})
	}
	return nil
}

func captureTeamDefActive(ctx context.Context, s store.Store, out *TeamDefActiveSection) error {
	out.Version = SectionVersion
	rows, err := s.SnapshotReadTeamDefActive(ctx)
	if err != nil {
		return fmt.Errorf("snapshot teamdef_active: %w", err)
	}
	out.Entries = make([]TeamDefActiveEntry, 0, len(rows))
	for _, r := range rows {
		out.Entries = append(out.Entries, TeamDefActiveEntry{
			Name:              r.Name,
			TenantID:          r.TenantID,
			DefID:             r.DefID,
			PromotedAt:        r.PromotedAt,
			PromotedByAgentID: r.PromotedByAgentID,
			Promoter:          promoterEntry(r.Promoter),
		})
	}
	return nil
}

// promoterEntry and promoterRow convert the team promoter capture; nil (not
// captured) stays nil both ways, so an uncaptured pointer never round-trips
// into a captured "unrestricted".
func promoterEntry(p *store.TeamDefPromoter) *TeamDefPromoterEntry {
	if p == nil {
		return nil
	}
	return &TeamDefPromoterEntry{
		OperatorKeyRestricted: p.OperatorKeyRestricted, Isolated: p.Isolated,
		ACLOwner: p.ACLOwner, ACLOwnerRecorded: !p.ACLOwnerUnrecorded,
		Class: p.Class,
	}
}

func promoterRow(e *TeamDefPromoterEntry) *store.TeamDefPromoter {
	if e == nil {
		return nil
	}
	return &store.TeamDefPromoter{
		OperatorKeyRestricted: e.OperatorKeyRestricted, Isolated: e.Isolated,
		// An owner present is recorded whatever the flag says: dropping it
		// would run the walks unnarrowed.
		ACLOwner: e.ACLOwner, ACLOwnerUnrecorded: !e.ACLOwnerRecorded && e.ACLOwner == nil,
		Class: e.Class,
	}
}

// defPromoterEntry and defPromoterRow convert an RFC HP promoter. An
// unrecorded one has no entry and an absent entry restores unrecorded, so a
// round trip never turns "unknown" into "nobody" or the reverse.
func defPromoterEntry(p store.DefPromoter) *DefPromoterEntry {
	if !p.Recorded() {
		return nil
	}
	return &DefPromoterEntry{Subject: p.Subject, Class: p.Class}
}

func defPromoterRow(e *DefPromoterEntry) store.DefPromoter {
	if e == nil {
		return store.DefPromoter{}
	}
	return store.DefPromoter{Subject: e.Subject, Class: e.Class}
}

// captureHookDefs mirrors captureTeamDefs against hook_defs.
func captureHookDefs(ctx context.Context, s store.Store, out *HookDefsSection) error {
	out.Version = SectionVersion
	rows, err := s.SnapshotReadHookDefs(ctx)
	if err != nil {
		return fmt.Errorf("snapshot hook_defs: %w", err)
	}
	out.Entries = make([]HookDefEntry, 0, len(rows))
	for _, r := range rows {
		out.Entries = append(out.Entries, HookDefEntry{
			DefID:            r.DefID,
			TenantID:         r.TenantID,
			Name:             r.Name,
			Version:          r.Version,
			ParentDefID:      r.ParentDefID,
			Definition:       r.Definition,
			Description:      r.Description,
			CreatedAt:        r.CreatedAt,
			CreatedByAgentID: r.CreatedByAgentID,
			CreatedByRunID:   r.CreatedByRunID,
			Retired:          r.Retired,
			ContentSHA256:    r.ContentSHA256,
			CodeAuthorClass:  r.CodeAuthorClass,
		})
	}
	return nil
}

func captureHookDefActive(ctx context.Context, s store.Store, out *HookDefActiveSection) error {
	out.Version = SectionVersion
	rows, err := s.SnapshotReadHookDefActive(ctx)
	if err != nil {
		return fmt.Errorf("snapshot hook_def_active: %w", err)
	}
	out.Entries = make([]HookDefActiveEntry, 0, len(rows))
	for _, r := range rows {
		out.Entries = append(out.Entries, HookDefActiveEntry{
			Name:              r.Name,
			TenantID:          r.TenantID,
			DefID:             r.DefID,
			PromotedAt:        r.PromotedAt,
			PromotedByAgentID: r.PromotedByAgentID,
			Promoter:          defPromoterEntry(r.Promoter),
		})
	}
	return nil
}

// captureMCPServerDefs mirrors captureSkillDefs against mcp_server_defs.
// v0.9.x dynamic MCP server registration substrate. Additive section —
// pre-v0.9.x readers don't know about it.
func captureMCPServerDefs(ctx context.Context, s store.Store, out *MCPServerDefsSection) error {
	out.Version = SectionVersion
	rows, err := s.SnapshotReadMCPServerDefs(ctx)
	if err != nil {
		return fmt.Errorf("snapshot mcp_server_defs: %w", err)
	}
	out.Entries = make([]MCPServerDefEntry, 0, len(rows))
	for _, r := range rows {
		out.Entries = append(out.Entries, MCPServerDefEntry{
			DefID:                  r.DefID,
			TenantID:               r.TenantID,
			Name:                   r.Name,
			Version:                r.Version,
			ParentDefID:            r.ParentDefID,
			Definition:             r.Definition,
			Description:            r.Description,
			CreatedAt:              r.CreatedAt,
			CreatedByAgentID:       r.CreatedByAgentID,
			CreatedByRunID:         r.CreatedByRunID,
			Retired:                r.Retired,
			BootstrappedFromStatic: r.BootstrappedFromStatic,
			ContentSHA256:          r.ContentSHA256,
		})
	}
	return nil
}

func captureMCPServerDefActive(ctx context.Context, s store.Store, out *MCPServerDefActiveSection) error {
	out.Version = SectionVersion
	rows, err := s.SnapshotReadMCPServerDefActive(ctx)
	if err != nil {
		return fmt.Errorf("snapshot mcp_server_def_active: %w", err)
	}
	out.Entries = make([]MCPServerDefActiveEntry, 0, len(rows))
	for _, r := range rows {
		out.Entries = append(out.Entries, MCPServerDefActiveEntry{
			Name:              r.Name,
			TenantID:          r.TenantID,
			DefID:             r.DefID,
			PromotedAt:        r.PromotedAt,
			PromotedByAgentID: r.PromotedByAgentID,
			Promoter:          defPromoterEntry(r.Promoter),
		})
	}
	return nil
}

// captureMemory builds the memory section. For each k/v row,
// captureEmbedding looks up the matching embedding (if any) and
// populates the wire shape. Backends without vector support
// (SQLite in v0.9.0, or Postgres without LOOMCYCLE_PGVECTOR_ENABLED)
// silently return nil → JSON null, matching the Phase 1 contract.
//
// Embedding-capture failures are fatal: a backend that can't
// answer MemoryEmbedGet for a row that should have an embedding
// indicates a corruption/consistency issue; the snapshot must
// fail loudly so operators investigate rather than silently
// shipping a degraded archive.
func captureMemory(ctx context.Context, s store.Store, m *sizeMeter, out *MemorySection) error {
	out.Version = SectionVersion
	rows, err := s.SnapshotReadMemory(ctx, metered(m, memoryEntry))
	if err != nil {
		return fmt.Errorf("snapshot memory: %w", err)
	}
	out.Entries = entriesOf(rows, memoryEntry)
	for i, r := range rows {
		// RFC BL: read the row's embedding under its own tenant partition, so
		// a multi-tenant DB round-trips per tenant.
		emb, err := captureEmbedding(ctx, s, r.TenantID, r.Scope, r.ScopeID, r.Key)
		if err != nil {
			return fmt.Errorf("snapshot memory embedding: %w", err)
		}
		if emb == nil {
			continue
		}
		b, err := json.Marshal(emb)
		if err != nil {
			return fmt.Errorf("snapshot memory embedding: %w", err)
		}
		// The entry was counted with "embedding":null.
		if err := m.addBytes(int64(len(b) - len("null"))); err != nil {
			return fmt.Errorf("snapshot memory embedding: %w", err)
		}
		out.Entries[i].Embedding = emb
	}
	prev, err := s.SnapshotReadMemoryPrevious(ctx, metered(m, memoryPreviousEntry))
	if err != nil {
		return fmt.Errorf("snapshot memory previous values: %w", err)
	}
	for _, p := range prev {
		out.Previous = append(out.Previous, memoryPreviousEntry(p))
	}
	return nil
}

// memoryEntry is a memory row without its embedding. Undated times stay nil
// rather than becoming a pointer to the zero instant: undated must serialise
// as an absent field, not as year 1.
func memoryEntry(r store.MemorySnapshotEntry) MemoryEntry {
	return MemoryEntry{
		TenantID:   r.TenantID,
		Scope:      string(r.Scope),
		ScopeID:    r.ScopeID,
		Key:        r.Key,
		Value:      r.Value,
		CreatedAt:  r.CreatedAt,
		UpdatedAt:  r.UpdatedAt,
		ExpiresAt:  timePtr(r.ExpiresAt),
		ObservedAt: timePtr(r.ObservedAt),
		ValidAt:    timePtr(r.ValidAt),
		InvalidAt:  timePtr(r.InvalidAt),
	}
}

func memoryPreviousEntry(p store.MemoryPreviousSnapshotEntry) MemoryPreviousEntry {
	return MemoryPreviousEntry{
		TenantID: p.TenantID, Scope: string(p.Scope), ScopeID: p.ScopeID, Key: p.Key, Value: p.Value,
		ExpiresAt: timePtr(p.ExpiresAt), CreatedAt: p.CreatedAt, SetAt: p.UpdatedAt, ReplacedAt: p.ReplacedAt, Deleted: p.Deleted,
		Origin: p.Provenance.Origin, Class: p.Provenance.Class, SourceSessionID: p.Provenance.SourceSessionID, SourceRunID: p.Provenance.SourceRunID,
		ObservedAt: timePtr(p.ObservedAt), ValidAt: timePtr(p.ValidAt), InvalidAt: timePtr(p.InvalidAt),
	}
}

// timePtr is nil for the zero instant, so an absent time stays absent.
func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// captureChannelDefs reads every runtime channel definition, every tenant's.
// ChannelsList is the unfiltered read of the `channels` table.
func captureChannelDefs(ctx context.Context, s store.Store, out *ChannelDefsSection) error {
	out.Version = SectionVersion
	rows, err := s.ChannelsList(ctx)
	if err != nil {
		return fmt.Errorf("snapshot channel_defs: %w", err)
	}
	out.Entries = make([]ChannelDefEntry, 0, len(rows))
	for _, r := range rows {
		entry := ChannelDefEntry{
			Name:        r.Name,
			TenantID:    r.TenantID,
			Description: r.Description,
			Scope:       r.Scope,
			Semantic:    r.Semantic,
			DefaultTTL:  r.DefaultTTL,
			MaxMessages: r.MaxMessages,
			Publisher:   r.Publisher,
			Period:      r.Period,
			Hold:        r.Hold,
			CreatedAt:   r.CreatedAt,
		}
		if !store.NoChannelHooks(r.Hooks) {
			entry.Hooks = r.Hooks
		}
		if !store.NoChannelWebhooks(r.Webhooks) {
			entry.Webhooks = r.Webhooks
		}
		out.Entries = append(out.Entries, entry)
	}
	return nil
}

func captureChannels(ctx context.Context, s store.Store, m *sizeMeter, cfg []ChannelConfigEntry, out *ChannelsSection) error {
	out.Version = SectionVersion
	if cfg == nil {
		out.Config = []ChannelConfigEntry{}
	} else {
		out.Config = cfg
	}
	msgs, err := s.SnapshotReadChannelMessages(ctx, metered(m, channelMessageEntry))
	if err != nil {
		return fmt.Errorf("snapshot channels.messages: %w", err)
	}
	out.Messages = entriesOf(msgs, channelMessageEntry)
	cursors, err := s.SnapshotReadChannelCursors(ctx)
	if err != nil {
		return fmt.Errorf("snapshot channels.cursors: %w", err)
	}
	out.Cursors = make([]ChannelCursorEntry, 0, len(cursors))
	for _, c := range cursors {
		out.Cursors = append(out.Cursors, ChannelCursorEntry{
			Channel:    c.Channel,
			TenantID:   c.TenantID,
			Scope:      string(c.Scope),
			ScopeID:    c.ScopeID,
			Subscriber: c.Subscriber,
			Cursor:     c.Cursor,
			UpdatedAt:  c.UpdatedAt,
		})
	}
	return m.section(nil, &out.Config, &out.Cursors)
}

func channelMessageEntry(m store.ChannelMessage) ChannelMessageEntry {
	return ChannelMessageEntry{
		ID:                 m.ID,
		Channel:            m.Channel,
		Scope:              string(m.Scope),
		ScopeID:            m.ScopeID,
		Payload:            m.Payload,
		PublishedAt:        m.PublishedAt,
		PublishedByUserID:  m.PublishedByUserID,
		TenantID:           m.TenantID,
		Origin:             m.Origin,
		HookTenant:         m.HookTenant,
		RequestedVisibleAt: timePtr(m.RequestedVisibleAt),
		ExpiresAt:          timePtr(m.ExpiresAt),
		VisibleAt:          timePtr(m.VisibleAt),
	}
}

func captureEvaluations(ctx context.Context, s store.Store, m *sizeMeter, out *EvaluationsSection) error {
	out.Version = SectionVersion
	rows, err := s.SnapshotReadEvaluations(ctx, metered(m, evaluationEntry))
	if err != nil {
		return fmt.Errorf("snapshot evaluations: %w", err)
	}
	out.Entries = entriesOf(rows, evaluationEntry)
	return nil
}

func evaluationEntry(r store.EvaluationRow) EvaluationEntry {
	return EvaluationEntry{
		EvalID:         r.EvalID,
		RunID:          r.RunID,
		DefID:          r.DefID,
		Score:          r.Score,
		Dimensions:     r.Dimensions,
		Judgement:      r.Judgement,
		Rationale:      r.Rationale,
		EmitterRole:    r.EmitterRole,
		EmitterAgentID: r.EmitterAgentID,
		EmitterRunID:   r.EmitterRunID,
		CreatedAt:      r.CreatedAt,
	}
}

// pausedRunInterruptFindings is the capture-time guard for the one table a
// paused run could depend on that no section carries: interrupts. A pending
// Interruption ask blocks INSIDE tool dispatch, and a pause parks a run only at
// an iteration boundary, so a paused run cannot be waiting on one — which is
// why the table travels in no section. A future interrupt kind that parks at a
// boundary would break that silently: the run would travel and its interrupt
// would not. So every paused run the envelope carries is checked, and one found
// with a pending interrupt is a capture finding — in the capture response, the
// log and the envelope, and re-emitted by every restore of it.
//
// A failed count fails the capture, as any other section read does: a guard
// that skips when it cannot look is not a guard.
func pausedRunInterruptFindings(ctx context.Context, s store.Store, runs []PausedRunEntry) ([]CaptureFindingEntry, error) {
	var out []CaptureFindingEntry
	for _, r := range runs {
		n, err := s.InterruptCountPendingByRun(ctx, r.RunID)
		if err != nil {
			return nil, fmt.Errorf("snapshot paused_runs: pending interrupts of run %s: %w", r.RunID, err)
		}
		if n > 0 {
			out = append(out, CaptureFindingEntry{
				Section: "paused_runs", TenantID: r.TenantID, Name: r.RunID,
				Field: "interrupts", Detector: detectorPendingInterrupt,
			})
		}
	}
	return out, nil
}

// capturePausedRuns reads runs with pause_state='paused' + their
// transcript events, which are what the model sees on resume.
func capturePausedRuns(ctx context.Context, s store.Store, m *sizeMeter, out *PausedRunsSection) error {
	out.Version = SectionVersion
	runs, err := s.ListPausedRuns(ctx)
	if err != nil {
		return fmt.Errorf("snapshot paused_runs: %w", err)
	}
	out.Entries = make([]PausedRunEntry, 0, len(runs))
	for _, r := range runs {
		entry := PausedRunEntry{
			RunID:         r.ID,
			AgentID:       r.AgentID,
			ParentAgentID: r.ParentAgentID,
			UserID:        r.UserID,
			UserTier:      r.UserTier,
			Agent:         r.Agent,
			AgentDefID:    r.AgentDefID,
			SessionID:     r.SessionID,
			StartedAt:     r.StartedAt,
			Model:         r.Model,
			PauseState:    r.PauseState,
			TenantID:      r.TenantID,
			ParentRunID:   r.ParentRunID,
			Interactive:   r.Interactive,           // F42: re-dispatch with correct park-vs-complete semantics
			ParentContext: r.ParentContext.Clone(), // v0.12.x: survive pause→snapshot→restore
			RunConfig:     r.RunConfig,             // resume on the run's own settings, not the def's current ones

			// The dedup keys go with the run, so a retry after the restore
			// still finds it.
			IdempotencyKey: r.IdempotencyKey,
			DeliveryAltKey: r.DeliveryAltKey,

			// Resume reads the confinement bits from the restored row.
			OperatorKeyRestricted:  r.OperatorKeyRestricted,
			Isolated:               r.Isolated,
			CredentialsNoUserScope: r.CredentialsNoUserScope,
			CredentialLend:         r.CredentialLend.Clone(),
			LendEligible:           r.LendEligible,
		}
		entry.TranscriptEvents = []TranscriptEvent{}
		if err := m.add(entry); err != nil {
			return fmt.Errorf("snapshot paused_runs: %w", err)
		}
		counted := m.n
		// Per-run transcript reads are best-effort: a single corrupt
		// row or transient DB error MUST NOT abort the whole capture.
		// Record the per-run error on the entry and continue with the
		// remaining runs + sections. Operators inspecting
		// TranscriptError can re-capture or recover manually. A capture
		// over its cap is no such error.
		events, terr := captureRunEvents(ctx, s, m, r.ID)
		var tooLarge *ErrSnapshotTooLarge
		if errors.As(terr, &tooLarge) {
			return fmt.Errorf("snapshot paused_runs: %w", terr)
		}
		if terr != nil {
			entry.TranscriptError = terr.Error()
			m.n = counted // the events read before the error do not travel
		} else {
			entry.TranscriptEvents = events
		}
		out.Entries = append(out.Entries, entry)
	}
	return nil
}

// runEventsPage is how many of a run's events captureRunEvents reads at once.
const runEventsPage = 500

// captureRunEvents reads one run's events, in seq order, a page at a time.
func captureRunEvents(ctx context.Context, s store.Store, m *sizeMeter, runID string) ([]TranscriptEvent, error) {
	out := []TranscriptEvent{}
	var after int64
	for {
		page, err := s.GetRunEventsSince(ctx, runID, after, runEventsPage)
		if err != nil {
			return nil, err
		}
		for _, e := range page {
			te := TranscriptEvent{Seq: e.Seq, TsNs: e.Timestamp.UnixNano(), Type: e.Type, Payload: e.Payload}
			if err := m.add(te); err != nil {
				return nil, err
			}
			out = append(out, te)
			after = e.Seq
		}
		if len(page) < runEventsPage {
			return out, nil
		}
	}
}

// captureQueuedRuns reads every queued run — of every replica: a snapshot is
// of the store — with the request it was queued with, less its sealed
// secrets, and its events so far.
func captureQueuedRuns(ctx context.Context, s store.Store, m *sizeMeter, out *QueuedRunsSection) error {
	out.Version = SectionVersion
	// Each request is counted as it is read, so the list ends at the cap; then
	// that count is taken back, and each run counted whole below.
	counted := m.n
	rows, err := s.ListQueuedRuns(ctx, "", time.Now().Add(time.Second), func(q store.QueuedRun) error {
		if len(q.Input) == 0 {
			return nil
		}
		input, _ := StripQueuedSecrets(q.Input)
		return m.section(nil, input)
	})
	if err != nil {
		return fmt.Errorf("snapshot queued_runs: %w", err)
	}
	m.n = counted
	out.Entries = make([]QueuedRunEntry, 0, len(rows))
	for _, q := range rows {
		r := q.Run
		place, inGroup, err := s.WalkPlaceGet(ctx, r.ID)
		if err != nil {
			return fmt.Errorf("snapshot queued_runs: %w", err)
		}
		if inGroup && place.Waited {
			// A process waits for its answer, and nothing else can start it.
			continue
		}
		input, dropped := StripQueuedSecrets(q.Input)
		entry := QueuedRunEntry{
			RunID: r.ID, AgentID: r.AgentID, UserID: r.UserID, UserTier: r.UserTier,
			Agent: r.Agent, SessionID: r.SessionID, StartedAt: r.StartedAt, TenantID: r.TenantID,
			Interactive: r.Interactive, OperatorKeyRestricted: r.OperatorKeyRestricted, Isolated: r.Isolated,
			CredentialsNoUserScope: r.CredentialsNoUserScope,
			LendEligible:           r.LendEligible,
			Retention:              r.Retention, ParentContext: r.ParentContext.Clone(),
			IdempotencyKey: r.IdempotencyKey, DeliveryAltKey: r.DeliveryAltKey,
			QueuedInput: input, SecretsDropped: dropped,
			TranscriptEvents: []TranscriptEvent{},
		}
		if inGroup {
			entry.WalkPlace = &WalkPlaceEntry{Group: place.Group, ChunkScope: place.ChunkScope, ChunkID: place.ChunkID}
		}
		// Best effort, as for a paused run: a failed read loses only the
		// queued event, never the run.
		if evs, err := s.GetRunEventsSince(ctx, r.ID, 0, 1000); err == nil {
			for _, e := range evs {
				entry.TranscriptEvents = append(entry.TranscriptEvents, TranscriptEvent{
					Seq: e.Seq, TsNs: e.Timestamp.UnixNano(), Type: e.Type, Payload: e.Payload,
				})
			}
		}
		if err := m.add(entry); err != nil {
			return fmt.Errorf("snapshot queued_runs: %w", err)
		}
		out.Entries = append(out.Entries, entry)
	}
	return nil
}

// StripQueuedSecrets removes the sealed per-run secrets from a queued run's
// stored request (the "secrets" member of the record the HTTP server writes,
// internal/api/http queuedRecord) and reports whether there were any. Bytes
// that do not decode as an object are returned as they are.
func StripQueuedSecrets(raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return raw, false
	}
	var rec map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rec); err != nil {
		return raw, false
	}
	if _, ok := rec["secrets"]; !ok {
		return raw, false
	}
	delete(rec, "secrets")
	out, err := json.Marshal(rec)
	if err != nil {
		return nil, true
	}
	return out, true
}

// captureInteractionHistory reads events ts >= sinceTs across all
// runs and sessions. Cost: O(events-in-store). Operators opt in
// per-capture; without opt-in the section is omitted entirely
// (omitempty on the InteractionHistory pointer in Sections).
//
// Phase 1 limitation: this reads every session's transcript and
// filters in-process. A future GetEventsSinceTs(ctx, since) store
// method would scope the read at the SQL level; that's a v0.9.x
// optimisation when interaction_history captures become routine.
func captureInteractionHistory(ctx context.Context, s store.Store, sinceTs time.Time, out *InteractionHistorySection) error {
	// Phase 1 simplification: this is implemented as a TODO with an
	// empty events slice. The architect blueprint flagged the
	// missing "GetEventsSinceTs" bulk-reader; rather than block
	// PR 2 on adding it, we ship the section shape with a documented
	// gap. PR 3 (restore) doesn't need this section to function;
	// it's strictly opt-in.
	//
	// When a consumer needs interaction_history, two implementation
	// paths exist:
	//   (a) Add SnapshotReadEventsSinceTs to the Store interface
	//       and a per-backend impl. Cheapest read; cleanest seam.
	//   (b) Iterate ListPausedRuns + per-session GetTranscript and
	//       filter in-process. Works today but O(sessions × events).
	// Defer the choice until a consumer surfaces the need.
	out.Events = []TranscriptEvent{}
	return nil
}
