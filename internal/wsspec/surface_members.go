package wsspec

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// SurfaceRoleOriginPrefix marks a message the core published for a person
// on a shared FluidUI surface (RFC IH §6.6): the role they held when it was
// published, recorded on the stored message so a later role change does
// not rewrite who did what. A message of an owner-only surface carries no
// such origin, as before.
const SurfaceRoleOriginPrefix = "surface_role:"

// SurfaceRoleOrigin is the origin a shared surface's message carries for a
// person of role.
func SurfaceRoleOrigin(role string) string { return SurfaceRoleOriginPrefix + role }

// SurfaceAgentOriginPrefix marks a message the core published for an agent
// member of a shared surface (RFC IH §6.10): the user it acts for follows,
// recorded at publish as a person's role is. Its role is RoleAgent.
const SurfaceAgentOriginPrefix = "surface_agent:"

// RoleAgent is the publisher role a listener's delivery names for an agent
// member's act (RFC IH §6.10): never owner, participant or viewer.
const RoleAgent = "agent"

// SurfaceAgentOrigin is the origin an agent member's message carries: the
// user it acts for.
func SurfaceAgentOrigin(actingFor string) string { return SurfaceAgentOriginPrefix + actingFor }

// SurfaceRoleOf is the role an origin records, and whether it records one:
// a person's role, or RoleAgent for an agent member's act.
func SurfaceRoleOf(origin string) (string, bool) {
	if _, ok := SurfaceActingFor(origin); ok {
		return RoleAgent, true
	}
	r, ok := strings.CutPrefix(origin, SurfaceRoleOriginPrefix)
	return r, ok && r != ""
}

// SurfaceActingFor is the user an agent member's message was published for,
// and whether origin records one.
func SurfaceActingFor(origin string) (string, bool) {
	u, ok := strings.CutPrefix(origin, SurfaceAgentOriginPrefix)
	return u, ok && u != ""
}

// presencePrefix starts the stored name of a surface's presence records
// (RFC IH §6.8): unaddressable, as memberStatePrefix is.
const presencePrefix = "_presence/"

// PresenceChannel is where the core keeps who has surface exposure open:
// one record per open page every PresenceEvery at most, each naming its
// person, so presence lives in the store and holds across replicas. Only
// the core writes it, and only the owning agent reads it (D12).
func PresenceChannel(exposure string) string { return presencePrefix + exposure }

// memberStatePrefix starts the stored name of a member's own page state.
// It starts with '_', so no declaration may name it, and it holds '/', so
// neither Split nor ParseRef reads it: no agent or application addresses it,
// and the workspace's release drops it with the rest of its prefix.
const memberStatePrefix = "_state/"

// MemberStatePrefix is the start of every member's own page state of
// surface exposure, relative to its workspace's prefix: what a persistent
// surface's park keeps with the surface's own channels (RFC IH §6.13.2).
func MemberStatePrefix(exposure string) string { return memberStatePrefix + exposure + "/" }

// MemberStateChannel is the channel a member's own bound input and host
// context of surface exposure are kept on (RFC IH §6.5): one message, the
// member's, written by the core alone, apart from the owner's state and
// every other member's. The subject is named by a digest, so the stored name
// carries no person's id.
func MemberStateChannel(exposure, subject string) string {
	sum := sha256.Sum256([]byte("loomcycle/surface-member-state/v1:" + subject))
	return memberStatePrefix + exposure + "/" + hex.EncodeToString(sum[:16])
}

// MemberSurfaceErrorChannel holds the last render error a member's page of
// surface exposure reported (RFC IH): one message, the runtime's record,
// apart from the owner's SurfaceErrorChannel, so one member's report never
// stands for the owner's or another member's. Unaddressable as
// MemberStateChannel is.
func MemberSurfaceErrorChannel(exposure, subject string) string {
	sum := sha256.Sum256([]byte("loomcycle/surface-member-error/v1:" + subject))
	return SurfaceErrorChannel + "/" + exposure + "/" + hex.EncodeToString(sum[:16])
}
