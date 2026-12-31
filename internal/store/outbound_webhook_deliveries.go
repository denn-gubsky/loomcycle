package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// The states of an outbound webhook delivery (RFC HX P3). A delivery is
// queued until one attempt settles it delivered, or the worker gives up on it:
// failed (an answer that retrying cannot change) or dead (attempts or age
// exhausted).
const (
	OutboundDeliveryQueued    = "queued"
	OutboundDeliveryDelivered = "delivered"
	OutboundDeliveryFailed    = "failed"
	OutboundDeliveryDead      = "dead"
)

// The two ways a delivery is queued: by an agent's Webhook op=send, or by a
// channel bound to the webhook.
const (
	OutboundDeliveryModeSend    = "send"
	OutboundDeliveryModeChannel = "channel"
)

// ErrOutboundQueueFull is OutboundDeliveryEnqueue's refusal when the tenant
// already has its cap of queued deliveries. Nothing was inserted.
var ErrOutboundQueueFull = errors.New("store: the tenant's outbound webhook queue is full")

// OutboundDeliveryTerminal reports whether state is one a delivery never
// leaves.
func OutboundDeliveryTerminal(state string) bool {
	switch state {
	case OutboundDeliveryDelivered, OutboundDeliveryFailed, OutboundDeliveryDead:
		return true
	}
	return false
}

// OutboundDelivery is one queued send of an outbound webhook: the outbox row
// (RFC HX P3). It holds no credential: the definition's $cred: references are
// resolved again at every attempt, so a rotated or revoked credential takes
// effect on the next one and the outbox never holds a secret at rest.
//
// A zero LeaseUntil or FinishedAt means "none" (no lease, not finished).
type OutboundDelivery struct {
	DeliveryID string `json:"delivery_id"`
	TenantID   string `json:"tenant_id,omitempty"`
	// UserID is the run's user, "" for a run with none.
	UserID    string `json:"user_id,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	RootRunID string `json:"root_run_id,omitempty"`
	// Name, Scope and ScopeID name the webhook at the level its definition
	// was resolved at; DefID is the version fixed at enqueue, so a later
	// promote does not change what a queued delivery sends.
	Name    string `json:"name"`
	Scope   string `json:"scope"`
	ScopeID string `json:"scope_id,omitempty"`
	DefID   string `json:"def_id"`
	Mode    string `json:"mode"`
	// Params is a JSON object, or empty for none.
	Params json.RawMessage `json:"params,omitempty"`
	// Body is the exact bytes to send, kept byte for byte.
	Body          json.RawMessage `json:"body,omitempty"`
	State         string          `json:"state"`
	Attempts      int             `json:"attempts"`
	MaxAttempts   int             `json:"max_attempts"`
	NextAttemptAt time.Time       `json:"next_attempt_at"`
	// ExpiresAt is CreatedAt plus the definition's maximum age; a delivery
	// not delivered by then goes dead.
	ExpiresAt      time.Time `json:"expires_at"`
	LeaseToken     string    `json:"lease_token,omitempty"`
	LeaseUntil     time.Time `json:"lease_until,omitempty"`
	LastStatus     int       `json:"last_status,omitempty"`
	LastError      string    `json:"last_error,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	FinishedAt     time.Time `json:"finished_at,omitempty"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
}

// OutboundDeliverySettlement is the outcome of one attempt, written by the
// lease holder. FinishedAt is used for a terminal State only (the store sets
// it to now when it is zero); NextAttemptAt matters for State queued only.
type OutboundDeliverySettlement struct {
	State         string
	Attempts      int
	NextAttemptAt time.Time
	LastStatus    int
	LastError     string
	FinishedAt    time.Time
}

// OutboundDeliveryFilter narrows OutboundDeliveryList; a zero field does not
// filter. Scope filters on (scope, scope_id) together, ScopeID "" included,
// so Scope "tenant" lists the tenant level and Scope "user" with a ScopeID
// lists that user's. BeforeCreatedAt and BeforeID are the previous page's
// last row; BeforeID is used only with a non-zero BeforeCreatedAt.
type OutboundDeliveryFilter struct {
	Scope, ScopeID, Name, State, RootRunID string
	BeforeCreatedAt                        time.Time
	BeforeID                               string
}

// OutboundDeliveryShare bounds what one claimer takes of one tenant's rows.
// The zero value sets no bound: a claim is then oldest first, whoever's.
type OutboundDeliveryShare struct {
	// PerTenant is the most rows of one tenant the claimer may hold at once,
	// those of InFlight included. 0: no bound, and InFlight is not read.
	PerTenant int
	// InFlight is how many rows of each tenant the claimer holds already.
	InFlight map[string]int
}

// OutboundDeliveryStore is the outbox of outbound webhook sends (RFC HX P3):
// delivered at least once by a worker that leases a row, attempts it, and
// settles the outcome with a compare-and-set on its lease. A lease, not a
// lock: a worker that dies mid-attempt holds nothing, and the row is claimable
// again when its lease lapses — which is why a delivery can be sent twice.
//
// Every tenant-facing read matches the tenant in the query.
type OutboundDeliveryStore interface {
	// OutboundDeliveryEnqueue inserts d as state queued. created is false,
	// and the EXISTING row is returned, when a row of d's tenant with the
	// same delivery_id exists, or when d.IdempotencyKey != "" and a row with
	// the same (tenant_id, root_run_id, name, idempotency_key) exists. When
	// maxPending > 0 and the tenant already has maxPending queued rows, it
	// returns ErrOutboundQueueFull and inserts nothing; the count and the
	// insert are in one transaction.
	OutboundDeliveryEnqueue(ctx context.Context, d OutboundDelivery, maxPending int) (row OutboundDelivery, created bool, err error)
	// OutboundDeliveryClaim leases up to limit queued rows that are due
	// (next_attempt_at <= now) and not leased (lease_until <= now or no
	// lease), oldest next_attempt_at first, each with a fresh random
	// lease_token and lease_until. Two concurrent claimers never get the same
	// row. A row past its expires_at is still claimed, so the worker settles
	// it dead rather than leaving it queued forever.
	//
	// With share.PerTenant set, the rows of a tenant at its bound are passed
	// over, whatever their number and age, and a tenant the claimer holds
	// nothing of gets its oldest row before any other tenant gets one more.
	// leaseUntil must then be after now.
	OutboundDeliveryClaim(ctx context.Context, now, leaseUntil time.Time, limit int, share OutboundDeliveryShare) ([]OutboundDelivery, error)
	// OutboundDeliverySettle records one attempt's outcome by the holder of
	// leaseToken and clears the lease. A compare-and-set on (delivery_id,
	// lease_token, state queued): false when the lease was lost or the row
	// is already terminal, so a delivery is settled once however many
	// workers race.
	OutboundDeliverySettle(ctx context.Context, deliveryID, leaseToken string, s OutboundDeliverySettlement) (bool, error)
	// OutboundDeliveryGet returns one delivery of tenantID; *ErrNotFound when
	// it is missing or another tenant's.
	OutboundDeliveryGet(ctx context.Context, tenantID, deliveryID string) (OutboundDelivery, error)
	// OutboundDeliveryList returns tenantID's deliveries newest first
	// (created_at, then delivery_id), filtered by f, at most limit.
	OutboundDeliveryList(ctx context.Context, tenantID string, f OutboundDeliveryFilter, limit int) ([]OutboundDelivery, error)
	// OutboundDeliveryCountPending is tenantID's queued rows.
	OutboundDeliveryCountPending(ctx context.Context, tenantID string) (int, error)
	// OutboundDeliveryPurgeFinished deletes up to limit terminal rows, of any
	// tenant, finished before `before`; returns how many.
	OutboundDeliveryPurgeFinished(ctx context.Context, before time.Time, limit int) (int, error)
	// OutboundDeliveryDeleteForUser deletes every delivery of (tenantID,
	// userID), any state, for subject erasure; returns how many. An empty
	// userID is refused: it would name every run that had no user.
	OutboundDeliveryDeleteForUser(ctx context.Context, tenantID, userID string) (int, error)
	// OutboundDeliveryCountForUser is how many rows DeleteForUser would
	// delete: (tenantID, userID)'s deliveries in any state. An erasure's dry
	// run and report count with it. An empty userID is refused, as there.
	OutboundDeliveryCountForUser(ctx context.Context, tenantID, userID string) (int, error)
}
