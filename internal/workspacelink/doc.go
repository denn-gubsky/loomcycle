// Package workspacelink holds the contract a workspace's declared channels
// are held to (RFC HL §2, §3, §6): the declaration's rules, the check of one
// message against a declared channel, and the per-minute rate gate.
//
// It is pure: it reads no store, bus or clock of its own (the gate's clock
// is injected), so the Workspace tool, the Channel tool's "@" names and the
// link the worker carries can all apply the same rules. The link's handler
// (RFC HL P2, PR 5) maps its typed errors to HTTP statuses: ErrTooLarge to
// 413, ErrInvalidMessage to 422, a closed gate to 429 with Retry-After.
package workspacelink
