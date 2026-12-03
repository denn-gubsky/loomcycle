// Package workspacelink holds the contract a workspace's declared channels
// are held to (RFC HL §2, §3, §6): the declaration's rules, the check of one
// message against a declared channel, the per-minute rate gate, and the
// Handler that performs a linked application's calls.
//
// The rules are pure: they read no store, bus or clock of their own (the
// gate's clock is injected), so the Workspace tool, the Channel tool's "@"
// names and the link's handler apply the same ones. The Handler (RFC HL P2,
// PR 5) is the one part that acts: it reads and acks under the workspace's
// own cursor and publishes through the channel writer, mapping the typed
// errors to HTTP statuses: ErrTooLarge to 413, ErrInvalidMessage to 422, a
// closed gate to 429 with Retry-After.
package workspacelink
