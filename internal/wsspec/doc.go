// Package wsspec holds the rules a workspace's own channels are named by
// (RFC HL §2, Storage): the reserved prefix they are stored under, the one
// prefix of a single workspace, a channel's stored name and the agent's
// "@<workspace>/<name>" reference to it, and which names may be declared.
//
// It is a leaf apart from internal/store and internal/workspace, as
// internal/teamspec is for a team's channels, because the store refuses a
// drop under any other prefix and the config layer, below both, refuses
// the prefix in a declared channel name.
package wsspec
