package credential

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/url"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
)

// systemUserID is channels.SystemPublisherUserID, the user the runs the
// runtime starts on nobody's behalf are attributed to. Not imported: the
// channels package pulls in the coordination layer. The engine's test pins
// the two together.
const systemUserID = "_system"

// Store is what the engine needs from persistence: the CredentialDef rows.
// The engine declares it rather than taking the whole store, which sits in a
// higher layer (RFC EX). CredentialDefGet reports a missing row with an error
// that has a NotFound() bool method returning true, as internal/store's
// *ErrNotFound does.
type Store interface {
	CredentialDefGet(ctx context.Context, tenantID, scope, scopeID, name string) (credentialdef.Row, error)
	CredentialDefList(ctx context.Context, tenantID, scope, scopeID string) ([]credentialdef.Row, error)
	// CredentialDefPutIf writes row only while its stored definition equals
	// prev; (false, nil) on a mismatch, a NotFound error when the row is gone.
	// It, Insert and Replace answer row with the times the store kept.
	CredentialDefPutIf(ctx context.Context, row credentialdef.Row, prev json.RawMessage) (credentialdef.Row, bool, error)
	// The next three write nothing and answer false when the row is not as
	// the caller read it: Insert when the name is taken, Replace and DeleteIf
	// when the row changed or is gone. There is no unconditional write here on
	// purpose: every write of the engine follows a read it depends on, and
	// another replica may write in between.
	CredentialDefInsert(ctx context.Context, row credentialdef.Row) (credentialdef.Row, bool, error)
	CredentialDefReplace(ctx context.Context, row, prev credentialdef.Row) (credentialdef.Row, bool, error)
	CredentialDefDeleteIf(ctx context.Context, prev credentialdef.Row) (bool, error)
}

// isNotFound reports whether err is the store's missing-row error. It asks the
// error what it is rather than naming *store.ErrNotFound, because the store
// sits in a higher layer (RFC EX); *store.ErrNotFound is the only error that
// answers.
func isNotFound(err error) bool {
	var nf interface{ NotFound() bool }
	return errors.As(err, &nf) && nf.NotFound()
}

// Engine is the domain layer over the credential store + crypto — the single
// entry point the credentialdef tool and the runtime-side $cred: resolver share.
// Its metadata-returning ops (Get/List/PutInline) strip the sealed definition;
// only Resolve produces a plaintext, and Resolve is called ONLY by runtime
// binding code (MCP $cred: substitution, provider/tool injection) — never a
// model-facing tool path.
type Engine struct {
	store  Store
	sealer *Sealer
	inline inlineBackend
	// now is the clock expires_at is judged against; time.Now outside tests.
	now func() time.Time
	// cryptoMu serialises the read-modify-write of a credential row by the
	// crypto-key operations, Delete and PutInline within this process, so they
	// do not make each other retry. Across replicas the store's conditional
	// writes decide (retryChanged).
	cryptoMu sync.Mutex
	// cleartext is the operator's private-host allowlist as it admits an
	// http allowed_urls entry (RFC IG). The zero value admits none.
	cleartext CleartextPolicy
	// audit records each use of a lent credential (RFC IK); nil records
	// nothing. Set once at boot (SetAudit).
	auditMu sync.Mutex
	audit   audit.Sink
	// holdsAgent says whether a member still holds an agent (holder.go).
	holdsAgent HoldsAgent
}

// EngineOption configures an Engine at construction.
type EngineOption func(*Engine)

// WithCleartextPolicy lets restricted credentials be stored for, and sent
// to, http URLs on the operator's private hosts (RFC IG). Without it every
// allowed_urls entry and every restricted send is https only.
func WithCleartextPolicy(p CleartextPolicy) EngineOption {
	return func(e *Engine) { e.cleartext = p }
}

// ErrUnopenable is returned when the credential a name resolves to is stored
// but its value cannot be opened: no LOOMCYCLE_SECRET_KEY is configured, the
// key does not open it (rotated without LOOMCYCLE_SECRET_KEY_PREVIOUS, or
// wrong), the seal is corrupt, or its backend is not readable by this build.
// It is held, not missing (HeldButUnusable): nothing may stand in for it. The
// wrapped message names the credential and the reason, never key material or
// stored bytes.
var ErrUnopenable = errors.New("credential: this credential is stored but its value cannot be opened")

// ErrExpired is returned when the credential a name resolves to has passed
// its expires_at. The wrapped message names the credential, its scope and
// when it expired — never its value.
var ErrExpired = errors.New("credential: this credential has expired")

// The span of times an int64 count of nanoseconds since 1970 can name.
var (
	minExpiry = time.Unix(0, math.MinInt64).UTC()
	maxExpiry = time.Unix(0, math.MaxInt64).UTC()
)

// NewEngine builds an Engine over a store and a Sealer (the Sealer may be
// disabled — no KEK — in which case PutInline fails and inline resolves error).
func NewEngine(st Store, sealer *Sealer, opts ...EngineOption) *Engine {
	e := &Engine{store: st, sealer: sealer, inline: inlineBackend{sealer: sealer}, now: time.Now}
	for _, o := range opts {
		o(e)
	}
	return e
}

// NormalizeAllowedURLs is the package NormalizeAllowedURLs under the engine's
// cleartext policy: what a credential's allowed_urls are checked with when it
// is created or placed.
func (e *Engine) NormalizeAllowedURLs(in *[]string) (*[]string, error) {
	return NormalizeAllowedURLsFor(in, e.cleartext)
}

// URLAllowed is the package URLAllowed under the engine's cleartext policy:
// the one rule every send and every authoring check that names a
// destination asks, so an http entry is honoured, or refused, the same way
// everywhere.
func (e *Engine) URLAllowed(allowed *[]string, target string) bool {
	return URLAllowedFor(allowed, target, e.cleartext)
}

// ErrCleartextNotHere refuses a restricted credential for an http URL to a
// caller that cannot keep the send to it on a private address: one that did
// not make its context with netguard.WithCleartextPinnable (it may resolve
// with one context and send with another, or send over gRPC or a proxy).
var ErrCleartextNotHere = errors.New("credential: this credential is restricted to an http URL, and this caller sends a restricted credential only over https")

// pinFor pins the request a restricted credential is about to be sent with
// (netguard.Pin). A target on plain http is pinned as cleartext
// (netguard.PinCleartext): its connection must then reach a private,
// loopback or link-local address, judged on the address actually connected
// to, so a listed name whose DNS answers a public address carries nothing
// across the internet in the clear. A context that cannot carry that pin is
// refused, never pinned without it.
func pinFor(ctx context.Context, name, target string) error {
	if u, err := url.Parse(target); err == nil && u.Scheme == "http" {
		if !netguard.PinCleartext(ctx) {
			return fmt.Errorf("%w (%q)", ErrCleartextNotHere, name)
		}
		return nil
	}
	if !netguard.Pin(ctx) {
		return fmt.Errorf("%w (%q)", ErrNotPinnable, name)
	}
	return nil
}

// InlineEnabled reports whether inline (encrypted) credentials can be stored.
func (e *Engine) InlineEnabled() bool { return e.sealer.Enabled() }

// CanResolve reports whether ANY credential could ever resolve in this build.
// The inline backend needs the Sealer enabled (a configured KEK); external
// backends are unimplemented stubs (RFC AR Phase 4), so nothing can resolve
// through them yet. Extend the disjunction here once an external backend is
// wired + configured.
//
// It must NOT be used to skip a lookup whose miss falls back to some other
// value (the operator's provider key, a host env var): with no KEK, a stored
// row is still the run's credential — one that cannot be opened — and the
// lookup has to find it to refuse it (ErrUnopenable). A caller whose miss
// and refusal end the same way (both refuse the call) may still use it.
func (e *Engine) CanResolve() bool { return e.sealer.Enabled() }

// Meta is what the engine tells a caller about a stored credential: the row
// with its sealed definition removed, and the URL restriction read out of it.
type Meta struct {
	credentialdef.Row
	// AllowedURLs is the credential's URL restriction: nil for none, empty
	// for "sent nowhere". Read from the stored row without opening the
	// secret, so it is what the row SAYS; a row whose list was changed
	// behind the engine's back shows the changed list and no longer resolves.
	AllowedURLs *[]string
	// Username is the user name stored with the value ("" for none).
	Username string
	// Expired reports that ExpiresAt has passed: the credential no longer
	// resolves, and is kept only so it can be seen and rotated.
	Expired bool
	// FormerHolder reports that a member wrote this agent-scope credential as
	// the agent's holder and no longer is: it does not resolve. Set by Get and
	// List only.
	FormerHolder bool
	// HolderErr is why FormerHolder is not known (ErrHolderUnknown), nil when
	// it is. Set by Get and List only.
	HolderErr error
	// LendFormerHolder reports that a member set LendTo as the agent's holder
	// and no longer is: no child may use the credential through it. Set by Get
	// and List only.
	LendFormerHolder bool

	// The crypto-key fields (RFC EP), read from the row without opening
	// anything; all zero for an ordinary credential. Usage is UsageCrypto for
	// a crypto key.
	Usage   string
	KeyType string
	// KeyBackend names the external KMS holding a crypto key (vault,
	// aws_kms, gcp_kms); "" for a key held here.
	KeyBackend     string
	Versions       []KeyVersion
	CurrentVersion int
	MinVersion     int

	// OAuth is an OAuth credential's config and status (RFC GB); nil for any
	// other. Usage is UsageOAuth for one. Never a token.
	OAuth *OAuthMeta

	// Replaced is set by a write of a secret, and by what it tells
	// WithRecordAhead, only: a credential of that name was there before.
	// Read for the audit record.
	Replaced bool
	// DroppedLend is set with Replaced: whom the credential was lent to before
	// a write that lends it to no one. DroppedLender is the member recorded as
	// having set that lend; nil when none is (an operator, or a lend set
	// before this was recorded).
	DroppedLend   []string
	DroppedLender *Writer
	// Unchanged is set by an operation on a crypto key that found nothing to
	// change and wrote nothing (a min_version already set).
	Unchanged bool
	// ReplacedPlacement is set with Replaced: the placer of the credential the
	// write replaced (RFC ID part B), "" when it was not a placed one. After a
	// placement, "" then means a former holder's.
	ReplacedPlacement string
}

// PutInline seals plaintext and upserts the row (create / update / rotate —
// rotation re-seals in place with a fresh nonce). allowedURLs is the URL
// restriction to store with it, already normalised (NormalizeAllowedURLs).
// Returns METADATA only. Fails with ErrNoKey when no KEK is configured.
//
// A nil allowedURLs means "the caller said nothing about it", and keeps the
// restriction the credential already has. Rotating a secret is the common
// second write, and a rotation that forgot the list must not quietly turn a
// restricted credential into one that can be sent anywhere. The restriction
// comes off by deleting the credential and creating it again.
//
// username, already checked (ValidUsername), is the user name to store with
// the value. nil keeps the one the credential has, so a rotation keeps it
// too; a pointer to "" removes it.
//
// expiresAt (nil for none) must be in the future and before 2262, which every
// store can hold. A new write replaces it, so a rotation without one clears it.
func (e *Engine) PutInline(ctx context.Context, id Identity, plaintext string, expiresAt *time.Time, allowedURLs *[]string, username *string) (Meta, error) {
	return e.PutInlineLendTo(ctx, id, plaintext, expiresAt, allowedURLs, username, nil)
}

// PutInlineLendTo is PutInline with the credential's lend_to (RFC IK),
// already checked (NormalizeLendTo). nil keeps the lend_to the credential
// has when the same writer wrote it (the owner, or the same placer), so a
// rotation keeps it; a write that takes over a placed credential drops the
// placer's lend. A pointer to an empty list lends to no one.
func (e *Engine) PutInlineLendTo(ctx context.Context, id Identity, plaintext string, expiresAt *time.Time, allowedURLs *[]string, username *string, lendTo *[]string) (Meta, error) {
	return e.putOwn(ctx, id, plaintext, expiresAt, allowedURLs, username, lendTo, false, nil)
}

// PutInlineUnplaced is PutInlineLendTo for a writer that may not take over a
// credential an operator placed: over one it is refused with
// ErrPlacementConflict, checked under the same lock as the write. writer, when
// not nil, is the member who may write it only by holding the agent: the
// credential then stops resolving once they no longer do (ErrFormerHolder).
func (e *Engine) PutInlineUnplaced(ctx context.Context, id Identity, plaintext string, expiresAt *time.Time, allowedURLs *[]string, username *string, lendTo *[]string, writer *Writer) (Meta, error) {
	return e.putOwn(ctx, id, plaintext, expiresAt, allowedURLs, username, lendTo, true, writer)
}

func (e *Engine) putOwn(ctx context.Context, id Identity, plaintext string, expiresAt *time.Time, allowedURLs *[]string, username *string, lendTo *[]string, keepPlaced bool, writer *Writer) (Meta, error) {
	if !e.sealer.Enabled() {
		return Meta{}, ErrNoKey
	}
	if err := e.checkExpiresAt(expiresAt); err != nil {
		return Meta{}, err
	}
	e.cryptoMu.Lock()
	defer e.cryptoMu.Unlock()
	return retryChanged(ctx, func() (Meta, error) {
		prev, err := e.stored(ctx, id)
		if err != nil {
			return Meta{}, err
		}
		if prev != nil && keepPlaced && prev.PlacedBy != "" {
			return Meta{}, ErrPlacementConflict
		}
		// The caller's own write replaces a credential an operator placed for
		// it (RFC ID part B), and the row is its own from then on: the write
		// carries no placed_by. Which placement it replaced is reported for
		// the audit (Meta.ReplacedPlacement).
		return e.putInlineOver(ctx, prev, id, plaintext, expiresAt, allowedURLs, username, "", lendTo, writer)
	})
}

// ErrRowChanged: the credential was changed by another writer between the
// read an operation decided on and its write, every time it was tried.
// Nothing was written; the caller may send the operation again.
var ErrRowChanged = errors.New("credential: this credential is being changed by another request; try again")

// maxWriteTries bounds retryChanged. Each lost race is another writer's
// success, so running out takes that many of them on one credential.
const maxWriteTries = 10

// writeRetryPause scales the pause between tries.
const writeRetryPause = 5 * time.Millisecond

// retryChanged runs op, which reads a row, decides and writes conditionally,
// again from its read while the write finds the row changed (ErrRowChanged).
// Deciding again is the point: what the other writer did may refuse op.
func retryChanged[T any](ctx context.Context, op func() (T, error)) (T, error) {
	for try := 1; ; try++ {
		out, err := op()
		if !errors.Is(err, ErrRowChanged) || try == maxWriteTries {
			return out, err
		}
		// A short pause of a random length, longer each time, so writers that
		// lost together do not meet again.
		select {
		case <-ctx.Done():
			return out, err
		case <-time.After(rand.N(time.Duration(try) * writeRetryPause)):
		}
	}
}

// stored returns the row under id, nil when there is none.
func (e *Engine) stored(ctx context.Context, id Identity) (*credentialdef.Row, error) {
	row, err := e.store.CredentialDefGet(ctx, id.TenantID, id.Scope, id.ScopeID, id.Name)
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

// insertRow creates row, or ErrKeyExists when its name is taken.
func (e *Engine) insertRow(ctx context.Context, row credentialdef.Row) (Meta, error) {
	if err := recordAhead(ctx, e.metaOfWritten(row)); err != nil {
		return Meta{}, err
	}
	wrote, ok, err := e.store.CredentialDefInsert(ctx, row)
	if err != nil {
		return Meta{}, err
	}
	if !ok {
		return Meta{}, fmt.Errorf("%w (%q in %s scope)", ErrKeyExists, row.Name, row.Scope)
	}
	return e.metaOfWritten(wrote), nil
}

// ErrPlacementConflict refuses a placement over a credential the scope's
// owner (the user or the agent) wrote itself, or that another operator
// placed; a placer's delete of a credential the owner wrote; and a write or
// delete of a placed credential by a caller that may not take one over
// (PutInlineUnplaced, DeleteUnplaced). Nothing is changed.
var ErrPlacementConflict = errors.New("credential: conflict: the credential of this name in that scope was not placed by you")

// ErrPlacementNeedsURLs refuses a placement with no allowed_urls: a
// credential placed for someone else always names where it may go.
var ErrPlacementNeedsURLs = errors.New("credential: a placed credential needs allowed_urls")

// PlaceInline is PutInline for a credential an operator places in a user's
// or an agent's scope (RFC ID part B). placedBy names the placer and is
// stored with the row. It never silently overwrites: a row of that name the
// owner wrote, or
// another placer placed, is refused with ErrPlacementConflict, and the write
// lands only on the row that check read. allowedURLs is required (ErrPlacementNeedsURLs).
func (e *Engine) PlaceInline(ctx context.Context, id Identity, plaintext string, expiresAt *time.Time, allowedURLs *[]string, username *string, placedBy string) (Meta, error) {
	return e.PlaceInlineLendTo(ctx, id, plaintext, expiresAt, allowedURLs, username, placedBy, nil)
}

// PlaceInlineLendTo is PlaceInline with the credential's lend_to (RFC IK),
// as PutInlineLendTo takes it.
func (e *Engine) PlaceInlineLendTo(ctx context.Context, id Identity, plaintext string, expiresAt *time.Time, allowedURLs *[]string, username *string, placedBy string, lendTo *[]string) (Meta, error) {
	if placedBy == "" {
		return Meta{}, errors.New("credential: a placement needs the placer's name")
	}
	if allowedURLs == nil {
		return Meta{}, ErrPlacementNeedsURLs
	}
	if !e.sealer.Enabled() {
		return Meta{}, ErrNoKey
	}
	if err := e.checkExpiresAt(expiresAt); err != nil {
		return Meta{}, err
	}
	e.cryptoMu.Lock()
	defer e.cryptoMu.Unlock()
	return retryChanged(ctx, func() (Meta, error) {
		prev, err := e.stored(ctx, id)
		if err != nil {
			return Meta{}, err
		}
		if prev != nil && prev.PlacedBy != placedBy {
			// One a former holder of the agent wrote is nobody's own any more,
			// and an operator may have no other way to replace it.
			former, err := e.formerHolder(ctx, *prev)
			if err != nil {
				return Meta{}, fmt.Errorf("credential: %q was not placed: %w", id.Name, err)
			}
			if !former {
				return Meta{}, ErrPlacementConflict
			}
		}
		return e.putInlineOver(ctx, prev, id, plaintext, expiresAt, allowedURLs, username, placedBy, lendTo, nil)
	})
}

// DeletePlaced deletes a credential a placer placed (RFC ID part B) and
// reports who placed it, or one a former holder of the agent wrote (placedBy
// ""): that one resolves for nobody and stands in the way of the next scope's,
// so an operator can clear it without starting a run. Any other row its owner
// wrote is refused with ErrPlacementConflict and kept. (false, "", nil) when
// there is no such row.
func (e *Engine) DeletePlaced(ctx context.Context, id Identity) (found bool, placedBy string, err error) {
	e.cryptoMu.Lock()
	defer e.cryptoMu.Unlock()
	found, err = retryChanged(ctx, func() (bool, error) {
		placedBy = ""
		row, err := e.stored(ctx, id)
		if err != nil || row == nil {
			return false, err
		}
		if row.PlacedBy == "" {
			former, err := e.formerHolder(ctx, *row)
			if err != nil {
				return true, fmt.Errorf("credential: %q was not deleted: %w", id.Name, err)
			}
			if !former {
				return true, ErrPlacementConflict
			}
		}
		placedBy = row.PlacedBy
		return e.deleteRow(ctx, *row)
	})
	return found, placedBy, err
}

// deleteRow deletes the row the caller read, or ErrRowChanged when it is no
// longer as read. A row that is gone by then reads as ErrRowChanged too, and
// the retry finds it missing.
func (e *Engine) deleteRow(ctx context.Context, row credentialdef.Row) (bool, error) {
	if err := recordAhead(ctx, e.metaOf(row)); err != nil {
		return false, err
	}
	ok, err := e.store.CredentialDefDeleteIf(ctx, row)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, ErrRowChanged
	}
	return true, nil
}

// putInlineOver is the shared body of PutInline and PlaceInline: it writes
// over prev, the row the caller read under id (nil for none), and answers
// ErrRowChanged when that is no longer what is stored.
func (e *Engine) putInlineOver(ctx context.Context, prev *credentialdef.Row, id Identity, plaintext string, expiresAt *time.Time, allowedURLs *[]string, username *string, placedBy string, lendTo *[]string, writer *Writer) (Meta, error) {
	// The upsert would replace a crypto key's every version with one secret,
	// destroying material that may still protect data; or an OAuth
	// credential's grant with a value nothing refreshes.
	if prev != nil {
		switch defKind(prev.Definition) {
		case kindCrypto:
			return Meta{}, fmt.Errorf("%w (%q in %s scope is a crypto key; rotate it instead)", ErrKeyExists, id.Name, id.Scope)
		case kindOAuth:
			return Meta{}, fmt.Errorf("%w (%q in %s scope is an OAuth credential; delete it first)", ErrKeyExists, id.Name, id.Scope)
		}
		// What a member chose does not pass to another writer's value: whom it
		// is lent to and the user name go, whether or not the member still
		// holds the agent. The URL restriction is kept, as ever: it only
		// narrows.
		if w := writerOf(prev.Definition); w != nil && (writer == nil || *writer != *w) {
			if lendTo == nil {
				lendTo = &[]string{}
			}
			if username == nil {
				username = new(string)
			}
		}
		// Nor whom a member lent another writer's value to.
		if w := lenderOf(prev.Definition); w != nil && (writer == nil || *writer != *w) && lendTo == nil {
			lendTo = &[]string{}
		}
	}
	if lendTo != nil && len(*lendTo) > 0 && id.Scope != "agent" {
		return Meta{}, ErrLendToScope
	}
	var lend []string
	var lender *Writer
	if lendTo != nil {
		if lend = *lendTo; len(lend) > 0 {
			lender = writer
		}
	} else if prev != nil && prev.PlacedBy == placedBy {
		lend, lender = prev.LendTo, lenderOf(prev.Definition)
	}
	if allowedURLs == nil && prev != nil {
		kept, err := e.existingRestriction(ctx, *prev, id)
		if err != nil {
			return Meta{}, err
		}
		allowedURLs = kept
	}
	name := ""
	if username != nil {
		name = *username
	} else if prev != nil {
		name = usernameOf(prev.Definition)
	}
	def, err := e.inline.sealInline(plaintext, id, allowedURLs, name, writer, lender)
	if err != nil {
		return Meta{}, err
	}
	row := credentialdef.Row{
		TenantID: id.TenantID, Scope: id.Scope, ScopeID: id.ScopeID, Name: id.Name,
		Backend: BackendInline, Definition: def, ExpiresAt: expiresAt, PlacedBy: placedBy, LendTo: lend,
	}
	if prev != nil {
		return e.replaceRow(ctx, row, *prev)
	}
	m, err := e.insertRow(ctx, row)
	if errors.Is(err, ErrKeyExists) {
		// Taken since the caller looked: decide again over what is there now.
		return Meta{}, ErrRowChanged
	}
	return m, err
}

// checkExpiresAt refuses an expires_at a credential cannot be created with.
func (e *Engine) checkExpiresAt(expiresAt *time.Time) error {
	// The SQLite store keeps the time as int64 nanoseconds, which wraps
	// outside this range: a "never, really" expiry of 2999 would read back
	// as a time long past and the credential would be refused from the day
	// it was stored.
	if expiresAt != nil && (expiresAt.Before(minExpiry) || expiresAt.After(maxExpiry)) {
		return fmt.Errorf("expires_at %s is outside the range a credential can store (%s to %s); leave it unset for no expiry",
			expiresAt.UTC().Format(time.RFC3339), minExpiry.Format(time.RFC3339), maxExpiry.Format(time.RFC3339))
	}
	// A credential created already expired could never be used: every lookup
	// would refuse it. That is always a mistake (a typo'd year, a stale
	// script), so say so at create rather than at the first failed send.
	if expiresAt != nil && !e.now().Before(*expiresAt) {
		return fmt.Errorf("expires_at %s is not in the future, so the credential could never be used; send a later time, or leave it unset for no expiry",
			expiresAt.UTC().Format(time.RFC3339))
	}
	return nil
}

// existingRestriction returns the URL restriction of row, the credential
// stored under id, or nil when it has none.
//
// The list is about to be sealed into the new value, so it has to be the one
// the old value was sealed with and not merely what the row says: the old
// value is opened to prove it. A restricted row that does not open is refused
// rather than carried over, since carrying it would turn an edited list into
// an authenticated one.
func (e *Engine) existingRestriction(ctx context.Context, row credentialdef.Row, id Identity) (*[]string, error) {
	allowed := restrictionOf(row.Definition)
	if allowed == nil || row.Backend != BackendInline {
		return nil, nil
	}
	if _, err := e.inline.Resolve(ctx, row.Definition, id); err != nil {
		return nil, fmt.Errorf("the stored credential is restricted to URLs and could not be opened to carry the restriction over (%w); send allowed_urls again, or delete the credential first", err)
	}
	return allowed, nil
}

// Get returns a credential's metadata. *ErrNotFound on a miss.
func (e *Engine) Get(ctx context.Context, id Identity) (Meta, error) {
	row, err := e.store.CredentialDefGet(ctx, id.TenantID, id.Scope, id.ScopeID, id.Name)
	if err != nil {
		return Meta{}, err
	}
	m := e.metaOf(row)
	e.markHolder(ctx, &m, row)
	return m, nil
}

// List returns metadata for a single (tenant, scope, scope_id) bucket.
func (e *Engine) List(ctx context.Context, tenantID, scope, scopeID string) ([]Meta, error) {
	rows, err := e.store.CredentialDefList(ctx, tenantID, scope, scopeID)
	if err != nil {
		return nil, err
	}
	out := make([]Meta, len(rows))
	for i := range rows {
		out[i] = e.metaOf(rows[i])
		e.markHolder(ctx, &out[i], rows[i])
	}
	return out, nil
}

// Delete removes a credential row. Returns (found, error). A crypto key is
// refused with ErrKeyInUse while any of its versions is at or above
// min_version: deleting it would destroy material that may still protect
// data.
//
// The Meta is the row as read under the write's own lock, so a caller records
// what was deleted and not what it read before; zero when there was none.
func (e *Engine) Delete(ctx context.Context, id Identity) (Meta, bool, error) {
	return e.deleteOwn(ctx, id, false)
}

// DeleteUnplaced is Delete for a caller that may not remove a credential an
// operator placed: one is refused with ErrPlacementConflict and kept.
func (e *Engine) DeleteUnplaced(ctx context.Context, id Identity) (Meta, bool, error) {
	return e.deleteOwn(ctx, id, true)
}

func (e *Engine) deleteOwn(ctx context.Context, id Identity, keepPlaced bool) (m Meta, found bool, err error) {
	e.cryptoMu.Lock()
	defer e.cryptoMu.Unlock()
	found, err = retryChanged(ctx, func() (bool, error) {
		m = Meta{}
		row, err := e.stored(ctx, id)
		if err != nil || row == nil {
			return false, err
		}
		m = e.metaOf(*row)
		if keepPlaced && row.PlacedBy != "" {
			return true, ErrPlacementConflict
		}
		if isCryptoDef(row.Definition) {
			if err := cryptoDeleteRefusal(*row); err != nil {
				return true, err
			}
		}
		return e.deleteRow(ctx, *row)
	})
	return m, found, err
}

// Resolved is a successful credential resolution: the plaintext plus the scope
// it was found in (for audit + the redactor).
type Resolved struct {
	Value   string
	Scope   string
	ScopeID string
	Backend string
	// AllowedURLs is the URL restriction the secret was stored with: nil for
	// none. Unlike Meta.AllowedURLs it is proven: the value would not have
	// opened with any other list.
	AllowedURLs *[]string
	// Username is the user name stored with the value ("" for none). Not
	// sealed with it: a caller uses it only beside the value, to a
	// destination the value is already allowed to reach.
	Username string
}

// Resolve finds a credential by NAME using scope precedence agent > user >
// tenant — the most specific wins, so a user's own token shadows a tenant
// default of the same name (per-user Telegram/Slack channels). It then decrypts
// via the row's backend. RUNTIME-SIDE ONLY: the returned plaintext must go
// straight to a header/env/provider, never into a transcript. agentName/userID
// may be "" (that scope is skipped). Returns (_, false, nil) when the name is
// absent from every visible scope.
//
// Resolve is for a caller that does not say where the secret is going. A
// credential that carries a URL restriction is therefore refused here with
// ErrRestricted: handing it out would be the very thing the restriction is
// there to stop. Use ResolveFor to name the destination.
func (e *Engine) Resolve(ctx context.Context, tenantID, agentName, userID, name string) (Resolved, bool, error) {
	return e.resolve(ctx, tenantID, agentName, userID, name, nil)
}

// ResolveFor is Resolve for a secret that is about to be sent to targetURL.
// A credential with a URL restriction resolves only when targetURL is under
// one of its entries, and is refused with ErrURLNotAllowed otherwise, before
// the secret is opened. An unrestricted credential resolves as with Resolve;
// a caller that requires a restriction checks Resolved.AllowedURLs, or
// passes a WithRestrictionRequired context.
//
// A restricted credential also pins the request: ctx must come from
// netguard.WithPinnable, and the request must be sent with it, so that its
// client follows no redirect away from targetURL. Without that it is refused
// with ErrNotPinnable.
func (e *Engine) ResolveFor(ctx context.Context, tenantID, agentName, userID, name, targetURL string) (Resolved, bool, error) {
	return e.resolve(ctx, tenantID, agentName, userID, name, &targetURL)
}

// agentScopeNameStore is the store query HeldByAnyAgent asks. It is optional
// so a Store without it (a test fake) answers "maybe", never "no".
type agentScopeNameStore interface {
	CredentialDefAgentScopeHas(ctx context.Context, tenantID, name string) (bool, error)
}

// HeldByAnyAgent reports whether name may be held in the agent scope of any
// agent of tenantID. A run sees only its own agent's scope, so a name that
// does not resolve for it may still be placed for another agent: that is a
// credential hidden from the run, not one that is gone. A store fault, or a
// store that cannot answer, reports true, so a caller that treats false as
// "deleted" fails closed.
func (e *Engine) HeldByAnyAgent(ctx context.Context, tenantID, name string) bool {
	st, ok := e.store.(agentScopeNameStore)
	if !ok {
		return true
	}
	held, err := st.CredentialDefAgentScopeHas(ctx, tenantID, name)
	return err != nil || held
}

func (e *Engine) resolve(ctx context.Context, tenantID, agentName, userID, name string, target *string) (Resolved, bool, error) {
	row, found, err := e.find(ctx, tenantID, agentName, userID, name)
	if found && lent(row, agentName) {
		// A use of another agent's credential through a lend (RFC IK) is
		// audited, used or refused, naming both agents.
		res, ok, rerr := e.resolveRow(ctx, tenantID, row, found, err, name, target)
		e.recordLendUse(ctx, tenantID, row, agentName, name, rerr)
		return res, ok, rerr
	}
	return e.resolveRow(ctx, tenantID, row, found, err, name, target)
}

// resolveRow is resolve once the row a name resolves to has been found.
func (e *Engine) resolveRow(ctx context.Context, tenantID string, row credentialdef.Row, found bool, err error, name string, target *string) (Resolved, bool, error) {
	// A crypto key or an OAuth credential is never handed out as a secret,
	// and the refusal does not fall through to a same-named credential
	// further down.
	if found && isCryptoDef(row.Definition) {
		return Resolved{}, false, cryptoKeyErr(name, row.Scope)
	}
	if found && isOAuthDef(row.Definition) {
		return Resolved{}, false, oauthCredentialErr(name, row.Scope)
	}
	if err != nil || !found {
		return Resolved{}, false, err
	}
	// The restriction is decided on the row that the name resolves to, and
	// before the secret is opened. It does not fall through to a less
	// specific scope: a restricted credential must not be bypassed by an
	// unrestricted one of the same name further down.
	allowed := restrictionOf(row.Definition)
	if allowed == nil && restrictionRequired(ctx) {
		return Resolved{}, false, fmt.Errorf("%w (%q)", ErrUnrestricted, name)
	}
	if allowed != nil {
		if target == nil {
			return Resolved{}, false, fmt.Errorf("%w (%q)", ErrRestricted, name)
		}
		if !e.URLAllowed(allowed, *target) {
			return Resolved{}, false, fmt.Errorf("%w (%q)", ErrURLNotAllowed, name)
		}
		if err := pinFor(ctx, name, *target); err != nil {
			return Resolved{}, false, err
		}
	}
	// Opening proves the list just checked is the one the secret was stored
	// with: it is part of what the value was sealed with.
	val, err := e.open(ctx, row, Identity{
		TenantID: tenantID, Scope: row.Scope, ScopeID: row.ScopeID, Name: name,
	})
	if err != nil {
		return Resolved{}, false, err
	}
	return Resolved{Value: val, Scope: row.Scope, ScopeID: row.ScopeID, Backend: row.Backend, AllowedURLs: allowed, Username: usernameOf(row.Definition)}, true, nil
}

// find returns the row a credential name resolves to for a run identity:
// the most specific of agent > user > tenant that holds the name.
// agentName / userID may be "" (that scope is skipped). found is false when
// the name is in no visible scope; a store fault other than not-found is
// returned. Every by-name lookup goes through here, so a rule about which
// row a name may resolve to is decided once.
//
// An expired row is found (found is true) and refused with ErrExpired. It
// does not fall through to a less specific scope, for the reason a
// restricted one does not: a user whose own token expired must be told so,
// not quietly sent under the tenant's token of the same name.
func (e *Engine) find(ctx context.Context, tenantID, agentName, userID, name string) (row credentialdef.Row, found bool, err error) {
	return e.findScopes(ctx, tenantID, agentName, userID, name, true)
}

// findScopes is find with the tenant scope optional (withTenant); the agent
// and user scopes are skipped by passing "" for them.
func (e *Engine) findScopes(ctx context.Context, tenantID, agentName, userID, name string, withTenant bool) (row credentialdef.Row, found bool, err error) {
	// The system user is no person: the runs the runtime starts on nobody's
	// behalf are attributed to it. Whoever stored a credential in its "user"
	// scope would have every such run send that in place of the tenant's.
	if userID == systemUserID {
		userID = ""
	}
	buckets := []struct{ scope, id string }{
		{"agent", agentName},
		{"user", userID},
	}
	for _, b := range buckets {
		if b.id == "" {
			continue // no identity for this scope on the run
		}
		row, found, err := e.findIn(ctx, tenantID, b.scope, b.id, name)
		if err != nil || found {
			return row, found, err
		}
	}
	// A name the run's parent lent this agent at its start (RFC IK) comes
	// from the parent's agent scope, or is refused: never the tenant's.
	if lend := lendFor(ctx, agentName, userID, name); lend != nil {
		return e.findLent(ctx, tenantID, lend, name)
	}
	if !withTenant {
		return credentialdef.Row{}, false, nil
	}
	return e.findIn(ctx, tenantID, "tenant", "", name)
}

// findIn is one scope's step of findScopes: (row, false, nil) when the name
// is not there, an expired row found and refused.
func (e *Engine) findIn(ctx context.Context, tenantID, scope, scopeID, name string) (credentialdef.Row, bool, error) {
	row, err := e.store.CredentialDefGet(ctx, tenantID, scope, scopeID, name)
	if err != nil {
		if isNotFound(err) {
			return credentialdef.Row{}, false, nil // not in this scope — try the next
		}
		return credentialdef.Row{}, false, err
	}
	if err := e.usableErr(ctx, row, name); err != nil {
		return row, true, err
	}
	return row, true, nil
}

// expired reports whether row has reached its expires_at. A credential is
// expired AT its expires_at, not after it: a value valid "until" a time is
// not handed out at that time.
func (e *Engine) expired(row credentialdef.Row) bool {
	return row.ExpiresAt != nil && !e.now().Before(*row.ExpiresAt)
}

// open returns row's value. Every failure to open it is ErrUnopenable (see
// there): the row exists, so whatever went wrong, the caller must refuse
// rather than treat the name as unknown.
func (e *Engine) open(ctx context.Context, row credentialdef.Row, id Identity) (string, error) {
	backend, err := e.backendFor(row.Backend)
	if err != nil {
		return "", unopenable(id.Name, row.Scope, err)
	}
	val, err := backend.Resolve(ctx, row.Definition, id)
	if err != nil {
		return "", unopenable(id.Name, row.Scope, err)
	}
	return val, nil
}

// unopenable wraps cause in ErrUnopenable, naming the credential. Only causes
// whose text is known to carry nothing stored are kept; any other (a
// malformed definition's parse error could quote stored bytes) is replaced
// by a plain description.
func unopenable(name, scope string, cause error) error {
	if errors.Is(cause, ErrNoKey) || errors.Is(cause, ErrDecrypt) || errors.Is(cause, ErrUnsupportedBackend) {
		return fmt.Errorf("%w (%q in %s scope): %w", ErrUnopenable, name, scope, cause)
	}
	return fmt.Errorf("%w (%q in %s scope): its stored definition cannot be read", ErrUnopenable, name, scope)
}

// unopenableErr is what a metadata-only check reports for a row it found but
// that Resolve could not open, as far as can be told WITHOUT opening it: no
// key configured, a backend this build cannot read, a definition that does
// not parse, or a value sealed under a key this server does not hold (a KEK
// rotated without _PREVIOUS, or a wrong one). A corrupt seal under a held key
// passes here and is refused when opened.
func (e *Engine) unopenableErr(row credentialdef.Row, name string) error {
	if !e.CanResolve() {
		return unopenable(name, row.Scope, ErrNoKey)
	}
	if row.Backend != BackendInline {
		if _, err := e.backendFor(row.Backend); err != nil {
			return unopenable(name, row.Scope, err)
		}
		return unopenable(name, row.Scope, fmt.Errorf("%w: %q", ErrUnsupportedBackend, row.Backend))
	}
	var d inlineDefinition
	if err := json.Unmarshal(row.Definition, &d); err != nil {
		return unopenable(name, row.Scope, err)
	}
	if !e.sealer.Holds(d.Value.KeyID) {
		return unopenable(name, row.Scope, ErrDecrypt)
	}
	return nil
}

// expiredErr is ErrExpired for an expired row, naming the credential, its
// scope and when it expired (never its value); nil otherwise.
func (e *Engine) expiredErr(row credentialdef.Row, name string) error {
	if !e.expired(row) {
		return nil
	}
	return fmt.Errorf("%w (%q in %s scope, expired %s); create it again with the same name to rotate it",
		ErrExpired, name, row.Scope, row.ExpiresAt.UTC().Format(time.RFC3339))
}

// ResolveToCompare returns the tenant-level credential name of tenantID for a
// caller that compares the value in process and sends it nowhere: a webhook's
// verification secret, checked against what a request carries. Only the
// tenant level is read — the secret belongs to whoever wrote the definition,
// not to a run's agent or user.
//
// A URL restriction (allowed_urls) says where a value may be sent. This one
// is sent nowhere, so a restricted credential resolves here as any other
// does; one restricted to no URL at all is the way to store a secret that
// must only ever be compared. Returns (_, false, nil) when the tenant has no
// such credential; one it holds that cannot be opened is ErrUnopenable.
func (e *Engine) ResolveToCompare(ctx context.Context, tenantID, name string) (string, bool, error) {
	row, err := e.store.CredentialDefGet(ctx, tenantID, "tenant", "", name)
	if err != nil {
		if isNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	if isCryptoDef(row.Definition) {
		return "", false, cryptoKeyErr(name, row.Scope)
	}
	if isOAuthDef(row.Definition) {
		return "", false, oauthCredentialErr(name, row.Scope)
	}
	// An expired verification secret verifies nothing: a webhook whose
	// secret lapsed refuses its deliveries rather than accepting them.
	if err := e.expiredErr(row, name); err != nil {
		return "", false, err
	}
	val, err := e.open(ctx, row, Identity{TenantID: tenantID, Scope: "tenant", Name: name})
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// HasToCompare reports whether ResolveToCompare would find name in tenantID:
// metadata only, nothing is opened. An authoring check asks it before saving
// a definition that names the credential.
func (e *Engine) HasToCompare(ctx context.Context, tenantID, name string) (bool, error) {
	row, err := e.store.CredentialDefGet(ctx, tenantID, "tenant", "", name)
	if err != nil {
		if isNotFound(err) {
			return false, nil
		}
		return false, err
	}
	// Held, but ResolveToCompare would refuse it.
	if isCryptoDef(row.Definition) {
		return false, cryptoKeyErr(name, row.Scope)
	}
	if isOAuthDef(row.Definition) {
		return false, oauthCredentialErr(name, row.Scope)
	}
	if err := e.expiredErr(row, name); err != nil {
		return false, err
	}
	if err := e.unopenableErr(row, name); err != nil {
		return false, err
	}
	return true, nil
}

// HasKey reports whether a credential named `name` exists in ANY scope visible
// to (tenantID, agentName, userID), using the SAME agent > user > tenant
// precedence as Resolve — but a METADATA-ONLY presence check: it calls
// CredentialDefGet and NEVER decrypts (no backend.Resolve), so RFC AX Layer-1
// credential-aware routing can test provider keyability without touching any
// plaintext. With no KEK nothing is tenant-keyable, and a stored row is
// reported as held-but-unusable (ErrUnopenable) rather than absent, so the
// operator's key never stands in for it. agentName / userID may be "" (that
// scope is skipped). Returns (false, nil) when absent from every visible scope; a
// store fault other than not-found propagates.
//
// An expired or URL-restricted credential is (false, ErrExpired /
// ErrRestricted), not (false, nil): the run HAS a key of that name, it just
// may not be used (HeldButUnusable), and a caller that treats "absent" as
// "use the operator's key instead" must not do so for it.
func (e *Engine) HasKey(ctx context.Context, tenantID, agentName, userID, name string) (bool, error) {
	row, found, err := e.find(ctx, tenantID, agentName, userID, name)
	if found && isCryptoDef(row.Definition) {
		return false, cryptoKeyErr(name, row.Scope)
	}
	if found && isOAuthDef(row.Definition) {
		return false, oauthCredentialErr(name, row.Scope)
	}
	if err != nil || !found {
		return false, err
	}
	if err := e.unopenableErr(row, name); err != nil {
		return false, err
	}
	// A URL-restricted credential is not a key a provider can be given:
	// Resolve refuses it, so reporting it here would promise a key the run
	// then does not get. Like an expired one, it is held, not absent.
	if restrictionOf(row.Definition) != nil {
		return false, fmt.Errorf("%w (%q)", ErrRestricted, name)
	}
	return true, nil // no decrypt needed
}

// Holder names the scope and scope id of the credential name resolves to for a
// run identity, by the precedence Resolve uses: whose key the run calls with.
// Metadata only, like HasKey. A credential that is held but may not be used is
// still found, with no error: the question is whose it is.
func (e *Engine) Holder(ctx context.Context, tenantID, agentName, userID, name string) (scope, scopeID string, found bool, err error) {
	row, found, err := e.find(ctx, tenantID, agentName, userID, name)
	if found {
		return row.Scope, row.ScopeID, true, nil
	}
	return "", "", false, err
}

// HeldButUnusable reports whether err, from a by-name lookup, means the run
// HOLDS a credential of that name that may not be used here: expired,
// written by a member who no longer holds the agent (or may not: the holder
// could not be read),
// restricted to URLs this use does not name or cover, or stored but not
// openable (no key, a wrong key, a corrupt seal), or of the wrong kind for
// the use (a crypto key on a secret path, an ordinary credential where a
// crypto key is named, a crypto key asked for as key material, an OAuth
// credential on a secret path or one not connected). That is not
// a miss. A caller that falls back to some other value when the run has no credential
// (the operator's provider key, an operator-allowlisted host variable) must
// not do so for it: the tenant's credential would be quietly replaced by the
// operator's, and the tenant never told.
func HeldButUnusable(err error) bool {
	return errors.Is(err, ErrExpired) || errors.Is(err, ErrFormerHolder) ||
		errors.Is(err, ErrHolderUnknown) || errors.Is(err, ErrRestricted) ||
		errors.Is(err, ErrURLNotAllowed) || errors.Is(err, ErrNotPinnable) ||
		errors.Is(err, ErrUnrestricted) ||
		errors.Is(err, ErrUnopenable) || errors.Is(err, ErrCryptoKey) ||
		errors.Is(err, ErrNotCryptoKey) || errors.Is(err, ErrUseKeyName) ||
		errors.Is(err, ErrAmbiguousKey) || errors.Is(err, ErrOAuthCredential) ||
		errors.Is(err, ErrNotOAuth) || errors.Is(err, ErrOAuthNotConnected) ||
		errors.Is(err, ErrOAuthReauthRequired) || errors.Is(err, ErrLendUnavailable)
}

// HasKeyFor is HasKey for a credential about to be sent to targetURL: it
// reports whether the name exists in a visible scope (found), and whether
// ResolveFor would hand it out for targetURL (usable) — unrestricted, or
// restricted to a list that covers targetURL. Metadata only, like HasKey: an
// authoring check can ask the question a send will ask, without decrypting.
// An expired credential is found and refused with ErrExpired, so the check
// can say why rather than blame its URL list.
func (e *Engine) HasKeyFor(ctx context.Context, tenantID, agentName, userID, name, targetURL string) (found, usable bool, err error) {
	row, found, err := e.find(ctx, tenantID, agentName, userID, name)
	if found && isCryptoDef(row.Definition) {
		return true, false, cryptoKeyErr(name, row.Scope)
	}
	if found && isOAuthDef(row.Definition) {
		return true, false, oauthCredentialErr(name, row.Scope)
	}
	if err != nil || !found {
		return found, false, err
	}
	if err := e.unopenableErr(row, name); err != nil {
		return true, false, err
	}
	allowed := restrictionOf(row.Definition)
	return true, allowed == nil || e.URLAllowed(allowed, targetURL), nil
}

func (e *Engine) backendFor(name string) (Backend, error) {
	switch name {
	case BackendInline:
		return e.inline, nil
	case BackendVault, BackendAWSSecretsManager, BackendGCPSecretManager, BackendOnePassword:
		return externalStub{name: name}, nil
	default:
		return nil, fmt.Errorf("credential: unknown backend %q", name)
	}
}

// metaOf reads what may be shown out of a row and drops the sealed Definition
// — the only shape that ever leaves the engine toward a caller or a log.
func (e *Engine) metaOf(row credentialdef.Row) Meta {
	m := Meta{AllowedURLs: restrictionOf(row.Definition), Username: usernameOf(row.Definition), Expired: e.expired(row)}
	cryptoMeta(&m, row.Definition)
	oauthMeta(&m, row.Definition)
	row.Definition = nil
	m.Row = row
	return m
}

// metaOfWritten is the Meta of a row this engine has just written, as the
// store's write answered it, never read back: another replica may have
// written since, and its version is not this caller's; and a read that fails
// must not turn a stored write into an error, or the caller sends it again.
// The times are the stored row's, so a client may keep updated_at to tell
// later whether the credential is still the one it wrote.
func (e *Engine) metaOfWritten(row credentialdef.Row) Meta {
	// As a read returns it: an empty list is no lend.
	row.LendTo = credentialdef.DecodeLendTo(credentialdef.EncodeLendTo(row.LendTo))
	return e.metaOf(row)
}
