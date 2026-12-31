package config

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// HumanDuration is a duration written the way an operator states a retention
// age: a Go duration ("12h", "90m", "1h30m"), optionally led by a whole or
// fractional number of days ("30d", "1d12h"). "0" is zero. A bare number with
// no unit is refused: nothing says whether it meant seconds, hours or days.
// So is an empty string: zero is "any age" to a family that deletes, and only
// a written zero may mean it.
type HumanDuration time.Duration

// Duration is d as a time.Duration.
func (d HumanDuration) Duration() time.Duration { return time.Duration(d) }

// ParseHumanDuration parses s as described on HumanDuration. A negative
// duration is refused: no setting that takes one has a meaning for it.
func ParseHumanDuration(s string) (time.Duration, error) {
	v := strings.TrimSpace(s)
	if v == "" {
		// A quoted "${VAR}" whose variable is unset or empty expands to this.
		return 0, errors.New("the value is empty (a ${VAR} that expanded to nothing reads this way); write a duration such as 30d or 12h, or 0s for zero")
	}
	if v == "0" {
		return 0, nil
	}
	rest := v
	var days float64
	// No Go duration unit contains a "d", so the first one ends the days part.
	if i := strings.IndexByte(v, 'd'); i >= 0 {
		n, err := strconv.ParseFloat(v[:i], 64)
		// ParseFloat reads "nan" and "inf" as numbers. NaN passes every range
		// check below and converts to zero.
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, fmt.Errorf("%q is not a duration such as 30d, 12h or 1d12h", s)
		}
		days, rest = n, v[i+1:]
	}
	var d time.Duration
	if rest != "" {
		var err error
		if d, err = time.ParseDuration(rest); err != nil {
			return 0, fmt.Errorf("%q is not a duration such as 30d, 12h or 1d12h", s)
		}
	}
	if days < 0 || d < 0 {
		return 0, fmt.Errorf("%q is negative", s)
	}
	const day = 24 * time.Hour
	// 106751 days is the most a time.Duration holds.
	if days > float64((1<<63-1)/int64(day)) {
		return 0, fmt.Errorf("%q is too long", s)
	}
	total := time.Duration(days*float64(day)) + d
	if total < 0 {
		return 0, fmt.Errorf("%q is too long", s)
	}
	return total, nil
}

// UnmarshalYAML reads a duration scalar.
func (d *HumanDuration) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: a duration is one value such as 30d or 12h", n.Line)
	}
	v, err := ParseHumanDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = HumanDuration(v)
	return nil
}

// MarshalYAML writes d in a form UnmarshalYAML reads back.
func (d HumanDuration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

// RetentionConfig is the `retention:` block: what the runtime deletes with
// age, and when. The sweeper runs only when Enabled is true; each family is
// off until its mode says otherwise, and a mode alone starts nothing.
type RetentionConfig struct {
	// Enabled starts the retention sweeper. Off by default: it deletes data.
	Enabled bool `yaml:"enabled,omitempty"`
	// Interval is how often the sweeper runs. Unset = 1h.
	Interval HumanDuration `yaml:"interval,omitempty"`
	// MaxPassDuration is how long one pass goes on deleting aged chats before
	// the rest waits for the next pass. Unset = 10m.
	MaxPassDuration *HumanDuration `yaml:"max_pass_duration,omitempty"`
	// ExportDir is where a family in export+prune mode writes what it is
	// about to delete: definitions, chats, retired agents' memory and empty
	// dossiers. One of those in that mode with no directory deletes nothing.
	// The memory-content family has no export and is refused that mode.
	ExportDir string `yaml:"export_dir,omitempty"`
	// Defs prunes old versions of substrate definitions.
	Defs RetentionDefs `yaml:"defs,omitempty"`
	// Chats deletes aged sessions with their runs and events; a pinned
	// session is exempt.
	Chats RetentionFamily `yaml:"chats,omitempty"`
	// Mem reclaims the memory of fully retired agents.
	Mem RetentionFamily `yaml:"mem,omitempty"`
	// MemContent prunes superseded memory content from live scopes;
	// evidential content is exempt at any age. Its mode is off or prune: it
	// has no export.
	MemContent RetentionFamily `yaml:"mem_content,omitempty"`
	// EmptyDossier deletes subject documents left with no facts and nothing
	// pointing at them. Off unless asked for: a dossier usually empties as a
	// side effect of someone else's erasure.
	EmptyDossier RetentionFamily `yaml:"empty_dossier,omitempty"`
	// UsageDetail is the age at which per-call usage rows are rolled up into
	// totals and deleted. It has no mode: the rollup always runs. Unset = 30d.
	UsageDetail RetentionAge `yaml:"usage_detail,omitempty"`
	// Trace is how long an indexed conversation turn stays searchable. It has
	// no mode: the trace index has its own switch. Unset = 30d.
	Trace RetentionAge `yaml:"trace,omitempty"`
}

// RetentionFamily is one retention family: whether it deletes, and from what
// age.
type RetentionFamily struct {
	// Mode is off (the default), prune, or export+prune.
	Mode string `yaml:"mode,omitempty"`
	// MaxAge is the age past which an item is eligible; 0 = any age. A family
	// whose mode deletes must set it, even to 0: with no minimum age the first
	// sweep deletes everything eligible, which has to be written down.
	MaxAge *HumanDuration `yaml:"max_age,omitempty"`
}

// RetentionDefs is the definitions family, which also keeps a number of
// versions whatever their age.
type RetentionDefs struct {
	Mode   string         `yaml:"mode,omitempty"`
	MaxAge *HumanDuration `yaml:"max_age,omitempty"`
	// KeepLastN is how many of the newest prunable versions of each
	// (tenant, name) are kept. Unset = 5; 0 keeps none.
	KeepLastN *int `yaml:"keep_last_n,omitempty"`
}

// RetentionAge is a retention age with no mode of its own.
type RetentionAge struct {
	MaxAge HumanDuration `yaml:"max_age,omitempty"`
}

// retentionDefsKeepLastNDefault is retention.defs.keep_last_n when unset.
const retentionDefsKeepLastNDefault = 5

// retentionAgeDefault is retention.usage_detail.max_age and
// retention.trace.max_age when unset: the fallback the usage rollup and the
// trace index each apply to a zero age.
const retentionAgeDefault = 30 * 24 * time.Hour

// Retention modes. The empty string is off.
const (
	RetentionModeOff         = "off"
	RetentionModePrune       = "prune"
	RetentionModeExportPrune = "export+prune"
)

// retentionFamilyView is one family as the load checks see it.
type retentionFamilyView struct {
	key    string // the yaml path of the family, e.g. retention.chats
	mode   string
	maxAge *HumanDuration
	// exports is whether the sweeper writes what this family deletes when
	// its mode is export+prune.
	exports bool
}

// families returns every family that has a mode.
func (r *RetentionConfig) families() []retentionFamilyView {
	return []retentionFamilyView{
		{"retention.defs", r.Defs.Mode, r.Defs.MaxAge, true},
		{"retention.chats", r.Chats.Mode, r.Chats.MaxAge, true},
		{"retention.mem", r.Mem.Mode, r.Mem.MaxAge, true},
		{"retention.mem_content", r.MemContent.Mode, r.MemContent.MaxAge, false},
		{"retention.empty_dossier", r.EmptyDossier.Mode, r.EmptyDossier.MaxAge, true},
	}
}

// age is a family's max_age, zero when the key is absent.
func age(d *HumanDuration) time.Duration {
	if d == nil {
		return 0
	}
	return d.Duration()
}

// applyRetention copies the `retention:` block into the settings the sweepers
// read. A mode the sweeper does not know is refused: read as off, it would
// keep data the operator asked to have deleted. So is export+prune on a
// family the sweeper has no export for: it would delete with no copy written
// while the mode says one is. So is a family that deletes with no max_age:
// "any age" deletes everything eligible on the first sweep, and has to be
// asked for with an explicit zero.
func applyRetention(cfg *Config) error {
	if err := validateDeletedRetention(cfg.Storage); err != nil {
		return err
	}
	// Beside the deleted window: both are storage keys checked once at load.
	if err := validateDocumentReleaseLimits(cfg.Storage.DocumentReleases); err != nil {
		return err
	}
	if err := validateSyncMaxChange(cfg.Storage); err != nil {
		return err
	}
	r := &cfg.Retention
	for _, f := range r.families() {
		switch f.mode {
		case "", RetentionModeOff, RetentionModePrune, RetentionModeExportPrune:
		default:
			return fmt.Errorf("%s.mode: %q is not off, prune or export+prune", f.key, f.mode)
		}
		if f.mode == RetentionModeExportPrune && !f.exports {
			return fmt.Errorf("%s.mode: this family has no export: export+prune would delete and write no copy, with or without retention.export_dir; use prune (the same deletion)", f.key)
		}
		if !retentionModeDeletes(f.mode) {
			continue
		}
		if f.maxAge == nil {
			return fmt.Errorf("%s.max_age: mode %s needs a max_age; with none, everything eligible is deleted on the first sweep (write max_age: 0s to mean exactly that)", f.key, f.mode)
		}
		if !r.Enabled {
			cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("%s.mode is %s but retention.enabled is not true: the retention sweeper does not run and nothing is deleted", f.key, f.mode))
		}
	}
	if r.Defs.KeepLastN != nil && *r.Defs.KeepLastN < 0 {
		return fmt.Errorf("retention.defs.keep_last_n: %d is negative (0 keeps no version)", *r.Defs.KeepLastN)
	}

	// Zero would delete nothing while the mode says it does.
	if d := r.MaxPassDuration; d != nil && d.Duration() < time.Second {
		return fmt.Errorf("retention.max_pass_duration: %s is under one second (unset means 10m)", d.Duration())
	}

	e := &cfg.Env
	e.RetentionInterval = r.Interval.Duration()
	e.RetentionMaxPassDuration = age(r.MaxPassDuration)
	e.RetentionExportDir = r.ExportDir
	// applyEnvCore set the defs defaults: mode "off", keep_last_n 5.
	if r.Defs.Mode != "" {
		e.RetentionDefsMode = r.Defs.Mode
	}
	e.RetentionDefsMaxAge = age(r.Defs.MaxAge)
	if r.Defs.KeepLastN != nil {
		e.RetentionDefsKeepLastN = *r.Defs.KeepLastN
	}
	e.RetentionChatsMode = r.Chats.Mode
	e.RetentionChatsMaxAge = age(r.Chats.MaxAge)
	e.RetentionMemMode = r.Mem.Mode
	e.RetentionMemMaxAge = age(r.Mem.MaxAge)
	e.RetentionMemContentMode = r.MemContent.Mode
	e.RetentionMemContentMaxAge = age(r.MemContent.MaxAge)
	e.RetentionEmptyDossierMode = r.EmptyDossier.Mode
	e.RetentionEmptyDossierMaxAge = age(r.EmptyDossier.MaxAge)
	e.UsageDetailRetention = r.UsageDetail.MaxAge.Duration()
	e.MemoryTraceMaxAge = r.Trace.MaxAge.Duration()
	e.RetentionEnabled = r.Enabled
	return nil
}

// DefaultDeletedRetentionDays is storage.deleted_retention_days when unset.
const DefaultDeletedRetentionDays = 30

// DeletedRetention is how long a deleted document or chunk stays restorable:
// storage.deleted_retention_days, or 30 days when it is unset.
func (s StorageConfig) DeletedRetention() time.Duration {
	days := DefaultDeletedRetentionDays
	if s.DeletedRetentionDays != nil {
		days = *s.DeletedRetentionDays
	}
	return time.Duration(days) * 24 * time.Hour
}

// validateDeletedRetention refuses a window outside 1 to 365 days at load.
func validateDeletedRetention(s StorageConfig) error {
	if d := s.DeletedRetentionDays; d != nil && (*d < 1 || *d > 365) {
		return fmt.Errorf("storage.deleted_retention_days: %d is outside 1 to 365 (days a deleted document stays restorable; unset means %d)", *d, DefaultDeletedRetentionDays)
	}
	return nil
}

// DefaultSyncMaxChangePercent is storage.sync_max_change_percent when unset.
const DefaultSyncMaxChangePercent = 30

// SyncMaxChangePercent is the share of a document's parts (or of a folder
// binding's documents) a document sync with a base may change before its
// mass-change guard stops it (RFC IC 3.8): storage.sync_max_change_percent, or
// 30 when unset. The guard never stops fewer than three.
func (s StorageConfig) SyncMaxChangePercent() int {
	if s.SyncMaxChangePct != nil {
		return *s.SyncMaxChangePct
	}
	return DefaultSyncMaxChangePercent
}

// validateSyncMaxChange refuses a share outside 1 to 100 at load: zero would
// stop every sync, and "no guard" is 100.
func validateSyncMaxChange(s StorageConfig) error {
	if p := s.SyncMaxChangePct; p != nil && (*p < 1 || *p > 100) {
		return fmt.Errorf("storage.sync_max_change_percent: %d is outside 1 to 100 (the share of parts one document sync may change; unset means %d)", *p, DefaultSyncMaxChangePercent)
	}
	return nil
}

// DocumentReleaseLimits is storage.document_releases (RFC IB §3.3). Each is
// unset for its default; zero or a negative value is refused at load, since
// "no limit" is what the limits exist to prevent.
type DocumentReleaseLimits struct {
	// MaxDocuments is the most documents one release records.
	MaxDocuments *int `yaml:"max_documents"`
	// MaxBytes is the most bytes one release records: its rows, bodies, assets
	// and statements as written, before bodies and assets are shared with
	// other releases.
	MaxBytes *int64 `yaml:"max_bytes"`
	// MaxPerRoot is the most releases kept under one root path of a scope.
	MaxPerRoot *int `yaml:"max_per_root"`
}

// Defaults for storage.document_releases.
const (
	DefaultDocumentReleaseMaxDocuments = 1000
	DefaultDocumentReleaseMaxBytes     = 256 << 20
	DefaultDocumentReleaseMaxPerRoot   = 100
)

// Documents is max_documents, or its default.
func (l DocumentReleaseLimits) Documents() int {
	if l.MaxDocuments != nil {
		return *l.MaxDocuments
	}
	return DefaultDocumentReleaseMaxDocuments
}

// Bytes is max_bytes, or its default.
func (l DocumentReleaseLimits) Bytes() int64 {
	if l.MaxBytes != nil {
		return *l.MaxBytes
	}
	return DefaultDocumentReleaseMaxBytes
}

// PerRoot is max_per_root, or its default.
func (l DocumentReleaseLimits) PerRoot() int {
	if l.MaxPerRoot != nil {
		return *l.MaxPerRoot
	}
	return DefaultDocumentReleaseMaxPerRoot
}

// validateDocumentReleaseLimits refuses a limit that is not positive at load.
func validateDocumentReleaseLimits(l DocumentReleaseLimits) error {
	if v := l.MaxDocuments; v != nil && *v < 1 {
		return fmt.Errorf("storage.document_releases.max_documents: %d is not positive (unset means %d)", *v, DefaultDocumentReleaseMaxDocuments)
	}
	if v := l.MaxBytes; v != nil && *v < 1 {
		return fmt.Errorf("storage.document_releases.max_bytes: %d is not positive (unset means %d)", *v, DefaultDocumentReleaseMaxBytes)
	}
	if v := l.MaxPerRoot; v != nil && *v < 1 {
		return fmt.Errorf("storage.document_releases.max_per_root: %d is not positive (unset means %d)", *v, DefaultDocumentReleaseMaxPerRoot)
	}
	return nil
}

func retentionModeDeletes(mode string) bool {
	return mode == RetentionModePrune || mode == RetentionModeExportPrune
}
