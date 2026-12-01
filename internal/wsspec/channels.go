package wsspec

import "strings"

// ChannelPrefix is the reserved prefix a workspace's declared channels are
// stored under: channel n of workspace W keeps its messages and cursors as
// "_ws/W/n", in the tenant scope. Releasing the workspace drops everything
// under its own prefix, so no channel outside the workspace may be stored
// under it.
const ChannelPrefix = "_ws/"

// WorkspaceChannelPrefix is the prefix every channel of workspace id is
// stored under, "_ws/<id>/". It does not check id; IsWorkspaceChannelPrefix
// does.
func WorkspaceChannelPrefix(id string) string {
	return ChannelPrefix + id + "/"
}

// IsWorkspaceChannelPrefix reports whether p is exactly one workspace's
// prefix: "_ws/<id>/" with a non-empty id holding no "/". Anything shorter
// ("_ws/", "_ws//") would name every workspace's channels, and anything
// longer one channel or a part of another workspace's id, so a drop by
// prefix takes only this form.
func IsWorkspaceChannelPrefix(p string) bool {
	rest, ok := strings.CutPrefix(p, ChannelPrefix)
	if !ok {
		return false
	}
	id, ok := strings.CutSuffix(rest, "/")
	return ok && id != "" && !strings.Contains(id, "/")
}
