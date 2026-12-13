package wsspec

import "strings"

// RefPrefix starts the name an agent gives a workspace channel in a Channel
// op, "@<workspace>/<name>" (RFC HL §2, D6). It is resolved against the
// calling run's own workspace, never stored.
const RefPrefix = "@"

// RuntimeChannel is the channel the runtime publishes its notices on in
// every workspace with a declaration (RFC HL §4): exited, lost, throttled.
// No declaration may name it, and it does not count against the bound on
// declared channels.
const RuntimeChannel = "_runtime"

// SurfaceErrorChannel holds a workspace's FluidUI surface's last render
// error (RFC IE §4.6): one message, the runtime's, which Surface op=state
// reads as last_error. Like RuntimeChannel it starts with '_', so no
// declaration may name it; unlike it, no agent or application reads it by
// name (ParseRef and Split refuse it): it is the runtime's record, kept in
// the store under the workspace's prefix so it goes with the workspace.
const SurfaceErrorChannel = "_surface_error"

// MaxChannelNameLen bounds a declared channel's name.
const MaxChannelNameLen = 32

// ValidChannelName reports whether name may be declared as one of a
// workspace's channels: 1 to MaxChannelNameLen of [a-z0-9_-], starting with
// a letter or a digit. RuntimeChannel fails it (it starts with '_'), so the
// runtime's own channel is never declarable.
func ValidChannelName(name string) bool {
	if name == "" || len(name) > MaxChannelNameLen {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		alnum := c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
		if !alnum && (i == 0 || (c != '_' && c != '-')) {
			return false
		}
	}
	return true
}

// validStoredChannel is a name a workspace channel may be stored under:
// a declarable one or the runtime's own.
func validStoredChannel(name string) bool {
	return name == RuntimeChannel || ValidChannelName(name)
}

// StoredName is the name channel name of workspace id is stored under,
// "_ws/<id>/<name>". It does not check either part; Split does.
func StoredName(id, name string) string {
	return WorkspaceChannelPrefix(id) + name
}

// Split is StoredName's inverse. ok is false unless stored is exactly
// "_ws/<id>/<name>" with a non-empty id holding no "/" and a name that is
// declarable or RuntimeChannel: a name under the prefix that is not one
// names no workspace's channel.
func Split(stored string) (id, name string, ok bool) {
	rest, found := strings.CutPrefix(stored, ChannelPrefix)
	if !found {
		return "", "", false
	}
	id, name, found = strings.Cut(rest, "/")
	if !found || id == "" || !validStoredChannel(name) {
		return "", "", false
	}
	return id, name, true
}

// ParseRef reads an agent's "@<workspace>/<name>". ok is false unless ref
// has exactly that shape with a non-empty workspace name holding no "/" and
// a name that is declarable or RuntimeChannel. Whether the workspace exists
// and is the caller's is for the resolver, which reads the run's own row.
func ParseRef(ref string) (ws, name string, ok bool) {
	rest, found := strings.CutPrefix(ref, RefPrefix)
	if !found {
		return "", "", false
	}
	ws, name, found = strings.Cut(rest, "/")
	if !found || ws == "" || !validStoredChannel(name) {
		return "", "", false
	}
	return ws, name, true
}

// IsReservedChannelName reports whether name may not be given to a channel
// declared anywhere else (the operator's config, a runtime ChannelDef): a
// name under ChannelPrefix would read and write a workspace's channels from
// outside it, and one starting RefPrefix would be read as a workspace
// reference by every Channel op.
func IsReservedChannelName(name string) bool {
	return strings.HasPrefix(name, ChannelPrefix) || strings.HasPrefix(name, RefPrefix)
}
