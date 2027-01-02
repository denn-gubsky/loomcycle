// Package limits implements RFC AW per-scope token budgets: an in-memory,
// month-to-date token counter per (operator | tenant | user) scope, checked at
// run admission against store-backed soft/hard ceilings.
//
// The counter is seeded at boot from the RFC AV usage ledger and incremented on
// every per-call usage record, so admission reads are O(1) with no per-run
// query. A scope with no limit row is unlimited (today's behavior). The window
// is the calendar month in UTC; counters reset on the first mutation after a
// month boundary. Enforcement is advisory (decision #O2): under multi-replica
// each replica counts its own calls at once and the others' at the next reload
// (ReloadUsage), so a hard ceiling can be overshot by what the other replicas
// spent since — budgets bound spend, they are not a security control.
// Fail-open on a store fault: a budgeting error must never take the runtime
// down.
package limits

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Store is the minimal store surface the tracker needs (RFC AW): what
// MonthToDate reads to seed the month-to-date counters, and the token_limits
// rows for the cached ceilings. Declared locally so the package depends only on
// what it uses.
type Store interface {
	MonthToDateStore
	TokenLimitsAll(ctx context.Context) ([]store.TokenLimitRow, error)
}

// MonthToDateStore is what MonthToDate reads: the usage ledger, and the usage
// a snapshot restore carried in from another instance.
type MonthToDateStore interface {
	UsageReport(ctx context.Context, q store.UsageQuery) ([]store.UsageAggregate, error)
	UsageCarryForMonth(ctx context.Context, month time.Time) ([]store.UsageCarryRow, error)
}

// UsageCounterStore is a store whose ledger writes also keep the month's totals,
// so that a reload reads those instead of adding up the ledger.
// RaiseUsageCounters compares the totals with the ledger, unless a replica did
// so less than every ago, and raises those that are behind.
type UsageCounterStore interface {
	UsageCounterTotals(ctx context.Context, month time.Time, tenants []string) ([]store.UsageCounterTotal, error)
	RaiseUsageCounters(ctx context.Context, month time.Time, every time.Duration) (bool, error)
}

// counterCheckInterval is how often a cluster compares the counters with the
// ledger. They differ for the calls from before the counters existed and, while
// a cluster is upgraded, for those an older binary records.
const counterCheckInterval = 10 * time.Minute

// UsageKey is one (tenant, user) pair; UserID is "" for runs with no user.
type UsageKey struct {
	TenantID string
	UserID   string
}

// tierPair is a scope's cached soft/hard ceilings; a nil pointer = that tier
// unset (no ceiling on that severity).
type tierPair struct {
	soft *int64
	hard *int64
}

// Decision is the admission verdict for a run (RFC AW). When Allowed is false a
// hard ceiling tripped and Refusal names it; when Allowed is true, Soft carries
// any soft ceilings the run has already crossed (emit as a warning at run start).
type Decision struct {
	Allowed bool
	Refusal *providers.LimitInfo
	Soft    []providers.LimitInfo
}

// Tracker holds the process-local month-to-date counters + the cached limits.
type Tracker struct {
	mu    sync.RWMutex
	store Store
	// now is the clock, injectable for tests. Defaults to time.Now.
	now func() time.Time

	month    time.Time        // current UTC month-start the counters cover
	operator int64            // operator-global MTD tokens
	tenant   map[string]int64 // tenant_id -> MTD tokens
	user     map[string]int64 // userKey(tenant, subject) -> MTD tokens

	// limits is the cached ceilings, keyed limitKey(scope, tenant, scopeID).
	limits map[string]tierPair
	// limitsGen counts the single-row cache writes (PutLimit, DeleteLimit). A
	// reload compares it before and after reading the store, so the older
	// snapshot it read never replaces a write that landed meanwhile.
	limitsGen uint64
}

// New builds a tracker over st. A nil store yields a no-op tracker: Check always
// allows and Add is a no-op, so a store-less deployment keeps today's unlimited
// behavior.
func New(st Store) *Tracker {
	return &Tracker{
		store:  st,
		now:    time.Now,
		tenant: map[string]int64{},
		user:   map[string]int64{},
		limits: map[string]tierPair{},
	}
}

// MonthStart returns the first instant (00:00 UTC) of now's calendar month —
// the budget window every counter covers.
func MonthStart(now time.Time) time.Time {
	y, m, _ := now.UTC().Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
}

// tokensOf sums the four token buckets — the total the budget counts (RFC AW #5).
func tokensOf(a store.UsageAggregate) int64 {
	return a.InputTokens + a.OutputTokens + a.CacheCreationTokens + a.CacheReadTokens
}

// MonthToDate is the token total per (tenant, user) for the UTC month starting
// at month: the ledger's usage since then, plus any usage a snapshot restore
// carried in for that month. It is the ONE computation behind both the
// tracker's Seed and a snapshot capture's month-to-date block, so what a
// capture carries is exactly what the source enforces — including usage it was
// itself carried, which a second hop (A→B→C) would otherwise lose.
//
// Only non-zero totals are returned.
func MonthToDate(ctx context.Context, st MonthToDateStore, month time.Time) (map[UsageKey]int64, error) {
	return monthToDate(ctx, st, month, []string{""})
}

// monthToDate reads the ledger once per tenant given; "" reads every tenant's.
func monthToDate(ctx context.Context, st MonthToDateStore, month time.Time, tenants []string) (map[UsageKey]int64, error) {
	var aggs []store.UsageAggregate
	for _, tenant := range tenants {
		got, err := st.UsageReport(ctx, store.UsageQuery{
			TenantID: tenant,
			From:     month,
			GroupBy:  []store.UsageDimension{store.UsageByTenant, store.UsageByUser},
		})
		if err != nil {
			return nil, err
		}
		aggs = append(aggs, got...)
	}
	spent := make(map[UsageKey]int64, len(aggs))
	for _, a := range aggs {
		spent[UsageKey{a.TenantID, a.UserID}] += tokensOf(a)
	}
	return addCarried(ctx, st, month, spent)
}

// countedToDate is monthToDate from the counters. A failed comparison with the
// ledger is logged: the counters then lack what only the ledger has.
func countedToDate(ctx context.Context, st MonthToDateStore, counters UsageCounterStore, month time.Time, tenants []string) (map[UsageKey]int64, error) {
	if _, err := counters.RaiseUsageCounters(ctx, month, counterCheckInterval); err != nil {
		slog.WarnContext(ctx, "limits: could not compare the usage counters with the ledger", "err", err)
	}
	totals, err := counters.UsageCounterTotals(ctx, month, tenants)
	if err != nil {
		return nil, err
	}
	spent := make(map[UsageKey]int64, len(totals))
	for _, t := range totals {
		spent[UsageKey{t.TenantID, t.UserID}] += t.Tokens
	}
	return addCarried(ctx, st, month, spent)
}

// addCarried adds the usage a restore carried in, and drops the zero totals.
func addCarried(ctx context.Context, st MonthToDateStore, month time.Time, out map[UsageKey]int64) (map[UsageKey]int64, error) {
	carried, err := st.UsageCarryForMonth(ctx, month)
	if err != nil {
		return nil, err
	}
	for _, c := range carried {
		out[UsageKey{c.TenantID, c.UserID}] += c.Tokens + c.Estimated
	}
	for k, v := range out {
		if v == 0 {
			delete(out, k)
		}
	}
	return out, nil
}

// Seed loads the current month-to-date counters (MonthToDate) and the ceilings
// from token_limits. Called once at boot; safe to call again. A no-op (nil) for
// a store-less tracker.
func (t *Tracker) Seed(ctx context.Context) error {
	if t == nil || t.store == nil {
		return nil
	}
	month := MonthStart(t.now())
	mtd, err := MonthToDate(ctx, t.store, month)
	if err != nil {
		return err
	}
	operator, tenant, user := scopeTotals(mtd)
	lm, err := t.loadLimits(ctx)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.month = month
	t.operator = operator
	t.tenant = tenant
	t.user = user
	t.limits = lm
	t.mu.Unlock()
	return nil
}

// PutLimit updates the ONE cached ceiling for a scope after a successful store
// write, so the new budget is enforced immediately. This deliberately avoids a
// full re-read of every row (loadLimits): a re-read can fail on a transient
// store fault, which would leave the row persisted-on-disk but the in-memory
// ceiling stale — a budget silently unenforced until the next reload/reboot.
// A single-key map write under the lock can't fail. Nil-safe (store-less no-op).
func (t *Tracker) PutLimit(row store.TokenLimitRow) {
	if t == nil || t.store == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.limits == nil {
		t.limits = map[string]tierPair{}
	}
	t.limits[limitKey(row.Scope, row.TenantID, row.ScopeID)] = tierPair{soft: row.SoftLimit, hard: row.HardLimit}
	t.limitsGen++
}

// DeleteLimit drops the cached ceiling for a scope after a successful store
// delete (→ unlimited again). Same rationale as PutLimit: an in-memory delete
// can't fail, so the cache never lags the persisted state. Nil-safe.
func (t *Tracker) DeleteLimit(scope, tenantID, scopeID string) {
	if t == nil || t.store == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.limits, limitKey(scope, tenantID, scopeID))
	t.limitsGen++
}

// ReloadLimits re-reads every token_limits row and replaces the cached
// ceilings. It is how a limit written on another replica (PUT /v1/_limits, or
// the budget a gate writes for a user it provisions) comes to be enforced
// here: each replica caches the rows it wrote itself and those it read at boot.
//
// A failed read keeps the cache as it is, so a store fault never leaves a
// persisted budget unenforced. A PutLimit or DeleteLimit that lands while the
// rows are being read is newer than the snapshot, so the snapshot is dropped
// rather than applied; the next reload picks both up. Nil-safe.
func (t *Tracker) ReloadLimits(ctx context.Context) error {
	if t == nil || t.store == nil {
		return nil
	}
	t.mu.RLock()
	gen := t.limitsGen
	t.mu.RUnlock()
	lm, err := t.loadLimits(ctx)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.limitsGen != gen {
		return nil
	}
	t.limits = lm
	return nil
}

// ReloadUsage re-reads the month-to-date usage every replica recorded, from the
// store's counters or else its ledger, and raises the counters here to it. It
// is how a call made through another replica comes to count here.
//
// It only raises. The read misses a call recorded here while it ran,
// and one whose ledger write failed; the counter holds both, and lowering it
// would forget them. The price is that usage erased from the ledger keeps
// counting until a restart, as it did before.
//
// With no ceiling cached there is nothing to enforce, and the ledger is not
// read. A read that a month boundary passed is dropped. Nil-safe.
func (t *Tracker) ReloadUsage(ctx context.Context) error {
	if t == nil || t.store == nil {
		return nil
	}
	t.mu.RLock()
	tenants := t.budgetedTenantsLocked()
	t.mu.RUnlock()
	if len(tenants) == 0 {
		return nil
	}
	month := MonthStart(t.now())
	var mtd map[UsageKey]int64
	var err error
	if counters, ok := t.store.(UsageCounterStore); ok {
		mtd, err = countedToDate(ctx, t.store, counters, month, tenants)
	} else {
		mtd, err = monthToDate(ctx, t.store, month, tenants)
	}
	if err != nil {
		return err
	}
	operator, tenant, user := scopeTotals(mtd)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rolloverLocked()
	if !t.month.Equal(month) {
		return nil
	}
	t.operator = max(t.operator, operator)
	for k, tok := range tenant {
		t.tenant[k] = max(t.tenant[k], tok)
	}
	for k, tok := range user {
		t.user[k] = max(t.user[k], tok)
	}
	return nil
}

// maxTenantReads is how many tenants a usage reload reads one by one before
// one read of the whole ledger is the cheaper way.
const maxTenantReads = 20

// budgetedTenantsLocked is which tenants' usage a reload has to read: those a
// ceiling is set for, found by the ledger's (tenant, time) index. {""} is every
// tenant: an operator ceiling counts them all, and the shared tenant "" cannot
// be asked for by itself. The counters of a tenant left out are not compared
// with anything.
func (t *Tracker) budgetedTenantsLocked() []string {
	seen := map[string]bool{}
	for k := range t.limits {
		scope, rest, _ := strings.Cut(k, "|")
		// A scope id may hold the separator; a tenant with one in its name reads
		// as a shorter name, so its reload falls back to every tenant.
		tenant, id, _ := strings.Cut(rest, "|")
		if scope == "operator" || tenant == "" || (scope == "tenant" && id != "") {
			return []string{""}
		}
		seen[tenant] = true
	}
	if len(seen) > maxTenantReads {
		return []string{""}
	}
	return slices.Collect(maps.Keys(seen))
}

// scopeTotals sums per-(tenant, user) usage into the three scopes' counters,
// keyed as Tracker keeps them.
func scopeTotals(mtd map[UsageKey]int64) (operator int64, tenant, user map[string]int64) {
	tenant, user = map[string]int64{}, map[string]int64{}
	for k, tok := range mtd {
		operator += tok
		tenant[k.TenantID] += tok
		user[userKey(k.TenantID, k.UserID)] += tok
	}
	return operator, tenant, user
}

// reloadTimeout bounds each reload by itself: a ledger read that hangs must not
// keep the ceilings from being read again.
const reloadTimeout = 30 * time.Second

func withReloadTimeout(ctx context.Context, reload func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, reloadTimeout)
	defer cancel()
	return reload(ctx)
}

// RunLimitsReloader reloads tr's ceilings every interval until ctx ends, and,
// when sharedLedger says other replicas write the same ledger, the usage
// counted against them. One process counts all of its own calls, so alone it
// has no reason to sum the month's ledger again. A failed reload is logged and
// what is cached stays in force.
func RunLimitsReloader(ctx context.Context, tr *Tracker, interval time.Duration, sharedLedger bool) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := withReloadTimeout(ctx, tr.ReloadLimits); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "limits: reload failed; the cached limits stay in force", "err", err)
			}
			if !sharedLedger {
				continue
			}
			if err := withReloadTimeout(ctx, tr.ReloadUsage); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "limits: usage reload failed; other replicas' latest calls are not counted here", "err", err)
			}
		}
	}
}

func (t *Tracker) loadLimits(ctx context.Context) (map[string]tierPair, error) {
	rows, err := t.store.TokenLimitsAll(ctx)
	if err != nil {
		return nil, err
	}
	lm := make(map[string]tierPair, len(rows))
	for _, r := range rows {
		lm[limitKey(r.Scope, r.TenantID, r.ScopeID)] = tierPair{soft: r.SoftLimit, hard: r.HardLimit}
	}
	return lm, nil
}

// Add increments the three scope counters (operator, tenant, user) by tokens and
// returns the tiers this add NEWLY crossed (was below the tier before this add,
// at or above it after) across the three scopes. Dedup once-per-run is the
// caller's job. A no-op returning nil for a store-less tracker or a zero add.
func (t *Tracker) Add(tenantID, userID string, tokens int64) []providers.LimitInfo {
	if t == nil || t.store == nil || tokens <= 0 {
		return nil
	}
	uk := userKey(tenantID, userID)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rolloverLocked()

	var crossed []providers.LimitInfo
	crossed = appendCrossings(crossed, "operator", "", t.operator, t.operator+tokens, t.limits[limitKey("operator", "", "")])
	t.operator += tokens

	tb := t.tenant[tenantID]
	crossed = appendCrossings(crossed, "tenant", tenantID, tb, tb+tokens, t.limits[limitKey("tenant", tenantID, "")])
	t.tenant[tenantID] = tb + tokens

	ub := t.user[uk]
	crossed = appendCrossings(crossed, "user", userID, ub, ub+tokens, t.limits[limitKey("user", tenantID, userID)])
	t.user[uk] = ub + tokens

	return crossed
}

// Check is the admission verdict for a run's (tenant, user): refuse when ANY
// scope's hard tier is set and month-to-date usage is at/over it (most-
// restrictive wins; the first tripped scope in operator→tenant→user order is
// named); otherwise allow, reporting any soft tiers already exceeded. A store-
// less tracker always allows.
func (t *Tracker) Check(tenantID, userID string) Decision {
	if t == nil || t.store == nil {
		return Decision{Allowed: true}
	}
	uk := userKey(tenantID, userID)
	t.mu.RLock()
	defer t.mu.RUnlock()

	// After a month boundary but before the next Add resets the counters, treat
	// usage as 0 so admission doesn't refuse against last month's total (Add
	// performs the actual reset on the next write).
	rolled := !MonthStart(t.now()).Equal(t.month)
	usedOf := func(cur int64) int64 {
		if rolled {
			return 0
		}
		return cur
	}

	scopes := []struct {
		scope, scopeID string
		used           int64
		tp             tierPair
	}{
		{"operator", "", usedOf(t.operator), t.limits[limitKey("operator", "", "")]},
		{"tenant", tenantID, usedOf(t.tenant[tenantID]), t.limits[limitKey("tenant", tenantID, "")]},
		{"user", userID, usedOf(t.user[uk]), t.limits[limitKey("user", tenantID, userID)]},
	}

	for _, sc := range scopes {
		if sc.tp.hard != nil && sc.used >= *sc.tp.hard {
			info := makeLimitInfo(sc.scope, sc.scopeID, "hard", sc.used, *sc.tp.hard)
			return Decision{Allowed: false, Refusal: &info}
		}
	}
	var soft []providers.LimitInfo
	for _, sc := range scopes {
		if sc.tp.soft != nil && sc.used >= *sc.tp.soft {
			soft = append(soft, makeLimitInfo(sc.scope, sc.scopeID, "soft", sc.used, *sc.tp.soft))
		}
	}
	return Decision{Allowed: true, Soft: soft}
}

// UsedFor returns a scope's current month-to-date token total (RFC AW), for the
// /v1/_limits UI showing usage against each ceiling. scopeID is the tenant id
// for scope=tenant and the user subject for scope=user.
func (t *Tracker) UsedFor(scope, tenantID, scopeID string) int64 {
	if t == nil || t.store == nil {
		return 0
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if !MonthStart(t.now()).Equal(t.month) {
		return 0 // a new month with no writes yet reads as zero spend
	}
	switch scope {
	case "operator":
		return t.operator
	case "tenant":
		return t.tenant[tenantID]
	case "user":
		return t.user[userKey(tenantID, scopeID)]
	}
	return 0
}

// TenantBudget is one tenant's month-to-date use against its token budget.
type TenantBudget struct {
	TenantID string
	Used     int64
	// Limit is the tenant's hard ceiling, else its soft one: the line a run
	// is refused at when there is one, else the line it is warned at.
	Limit int64
}

// TenantBudgets reports every tenant with a tenant-scope ceiling and its
// month-to-date use, from the in-memory counters and cache only: it is read on
// every /metrics scrape. Nil-safe; empty for a store-less tracker.
func (t *Tracker) TenantBudgets() []TenantBudget {
	if t == nil || t.store == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	rolled := !MonthStart(t.now()).Equal(t.month)
	var out []TenantBudget
	for k, tp := range t.limits {
		scope, rest, _ := strings.Cut(k, "|")
		if scope != "tenant" {
			continue
		}
		tenant, _, _ := strings.Cut(rest, "|")
		var limit int64
		switch {
		case tp.hard != nil:
			limit = *tp.hard
		case tp.soft != nil:
			limit = *tp.soft
		default:
			continue
		}
		used := t.tenant[tenant]
		if rolled {
			used = 0 // a new month with no writes yet reads as zero spend
		}
		out = append(out, TenantBudget{TenantID: tenant, Used: used, Limit: limit})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TenantID < out[j].TenantID })
	return out
}

// AddCarried adds usage a snapshot restore just carried in for (tenant, user)
// to the three counters, so a restored month-to-date is enforced at once rather
// than at the next Seed. tokens is how much the stored carry GREW, which keeps
// the counters equal to ledger + stored carry. Unlike Add it reports no
// crossings: nothing ran, so there is no run to warn. Usage for a month other
// than the current one is ignored — the counters cover this month only. An
// in-memory write that cannot fail, the same reason PutLimit exists. Nil-safe.
func (t *Tracker) AddCarried(month time.Time, tenantID, userID string, tokens int64) {
	if t == nil || t.store == nil || tokens <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rolloverLocked()
	if !month.Equal(t.month) {
		return
	}
	t.operator += tokens
	t.tenant[tenantID] += tokens
	t.user[userKey(tenantID, userID)] += tokens
}

// rolloverLocked resets the counters when the wall clock has crossed into a new
// calendar month. Caller must hold the write lock.
func (t *Tracker) rolloverLocked() {
	if cur := MonthStart(t.now()); !cur.Equal(t.month) {
		t.month = cur
		t.operator = 0
		t.tenant = map[string]int64{}
		t.user = map[string]int64{}
	}
}

// appendCrossings appends a LimitInfo for each tier (soft, then hard) that the
// [before, after) increment newly crossed.
func appendCrossings(dst []providers.LimitInfo, scope, scopeID string, before, after int64, tp tierPair) []providers.LimitInfo {
	if tp.soft != nil && before < *tp.soft && after >= *tp.soft {
		dst = append(dst, makeLimitInfo(scope, scopeID, "soft", after, *tp.soft))
	}
	if tp.hard != nil && before < *tp.hard && after >= *tp.hard {
		dst = append(dst, makeLimitInfo(scope, scopeID, "hard", after, *tp.hard))
	}
	return dst
}

func userKey(tenantID, subject string) string { return tenantID + "\x00" + subject }

func limitKey(scope, tenantID, scopeID string) string {
	return scope + "|" + tenantID + "|" + scopeID
}

func makeLimitInfo(scope, scopeID, severity string, used, limit int64) providers.LimitInfo {
	// The operator scope's used/limit are PLATFORM-WIDE aggregates summed across
	// every tenant. This LimitInfo is delivered over a RUN channel — the 429
	// refusal body, the SSE/transcript limit event, the gRPC event, the MCP
	// spawn_run result — all visible to the run's own tenant+user. Exposing the
	// operator figures to a tenant is therefore a cross-tenant oracle (a tenant
	// could subtract its own spend to infer other tenants' aggregate activity),
	// which is exactly what writeTokenLimitError promises NOT to do. Redact the
	// numbers here and carry only severity + a generic message; an operator still
	// reads the real operator figures from the admin console (/v1/_limits →
	// Tracker.UsedFor), which never routes through this constructor.
	if scope == "operator" {
		return providers.LimitInfo{
			Scope:    scope,
			Severity: severity,
			Window:   "month",
			Message:  fmt.Sprintf("service %s token budget reached; please retry later", severity),
		}
	}
	label := scope
	if scopeID != "" {
		label = scope + " " + scopeID
	}
	return providers.LimitInfo{
		Scope:    scope,
		ScopeID:  scopeID,
		Severity: severity,
		Window:   "month",
		Used:     used,
		Limit:    limit,
		Message:  fmt.Sprintf("%s %s token budget reached: %d of %d tokens this month", label, severity, used, limit),
	}
}
