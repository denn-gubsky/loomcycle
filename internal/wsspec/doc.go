// Package wsspec holds the rules a workspace's own channels are named by
// (RFC HL §2, Storage): the reserved prefix they are stored under and the
// one prefix of a single workspace.
//
// It is a leaf apart from internal/store and internal/workspace, as
// internal/teamspec is for a team's channels, because the store refuses a
// drop under any other prefix and the config layer, below both, will refuse
// the prefix in a declared channel name.
package wsspec
