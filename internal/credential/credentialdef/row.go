// Package credentialdef holds the stored form of an RFC AR CredentialDef: the
// row the credential engine reads and writes and the store persists.
//
// It is a leaf of its own rather than a type in package credential because the
// store imports it (the store sits above the credential layer, RFC EX) while
// package credential's own tests open a real store. With the row in package
// credential, those tests would import a store that imports credential — an
// import cycle.
package credentialdef

import (
	"encoding/json"
	"time"
)

// Row is a single RFC AR credential: a named secret scoped to a
// (tenant, scope, scope_id) bucket. Definition holds ONLY sealed ciphertext
// (inline backend) or an external-backend pointer — NEVER a plaintext secret;
// callers that surface a row to a client MUST strip Definition (metadata-only).
type Row struct {
	// TenantID is the RFC N tenant-isolation axis. "" = shared/operator/legacy.
	// Set from the authoritative principal at the write site, never the wire.
	TenantID string `json:"tenant_id,omitempty"`
	// Scope is "tenant" | "user" | "agent". ScopeID is "" for tenant, the user
	// subject for user scope, the agent name for agent scope — together with
	// name they form the row key, so user A's token can't collide with B's.
	Scope   string `json:"scope"`
	ScopeID string `json:"scope_id"`
	Name    string `json:"name"`
	// Backend is "inline" (sealed value) | "vault" | "aws_sm" | "gcp_sm" |
	// "onepassword" (pointer only).
	Backend string `json:"backend"`
	// Definition is the sealed value ({"value":{key_id,nonce,ciphertext}}) for
	// inline, or the external pointer JSON. Never plaintext, never logged.
	Definition json.RawMessage `json:"definition"`
	// ExpiresAt is when the credential stops resolving; nil = no expiry. The
	// credential engine refuses an expired row on every by-name lookup; the
	// row is kept so it can be listed and rotated.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// PlacedBy names the operator who placed this user-scope credential for
	// the user (RFC ID part B); "" for one the user wrote themselves. A plain
	// put writes it as given, so the user's own create clears it.
	PlacedBy string `json:"placed_by,omitempty"`
	// LendTo names the child agents (names or `/`-globs, matched as a
	// `spawn:` list is) that may use this agent-scope credential when the
	// agent it belongs to starts them in a run with no user scope (RFC IK).
	// nil for none; only an agent-scope row carries it. Metadata, never a
	// secret.
	LendTo    []string  `json:"lend_to,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// EncodeLendTo is how both stores keep LendTo in their lend_to column: a JSON
// array, or "" for none. One function for both, so they cannot drift.
func EncodeLendTo(lendTo []string) string {
	if len(lendTo) == 0 {
		return ""
	}
	b, err := json.Marshal(lendTo)
	if err != nil {
		return ""
	}
	return string(b)
}

// DecodeLendTo reads a lend_to column back. A value that does not parse
// lends to no one: a lend is a grant, and a grant that cannot be read is
// not one.
func DecodeLendTo(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil || len(out) == 0 {
		return nil
	}
	return out
}
