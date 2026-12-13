package tools

// DocumentSyncPolicyValue is the per-run document sync grant (RFC IC 3.8, ruling
// Q8): which directions a run may bind a document to an outside copy in, and
// sync it in, through Document set_remote, sync, diff_remote and unbind. A push writes to
// someone else's system, so the grant is DEFAULT-DENY: the zero value allows
// neither from a run, whatever the run may write. Off-run callers are not
// asked (the document's own sync and write checks still are).
type DocumentSyncPolicyValue struct{ Pull, Push bool }

// DocumentSyncFor is the policy an agent definition's document_sync declares.
// Unknown values are ignored here because config.ValidateDocumentSync refuses
// them wherever a definition is written. Unlike git_remote, push does not need
// pull: a binding that only pushes reads nothing from the remote.
func DocumentSyncFor(dirs []string) DocumentSyncPolicyValue {
	var v DocumentSyncPolicyValue
	for _, d := range dirs {
		switch d {
		case "pull":
			v.Pull = true
		case "push":
			v.Push = true
		}
	}
	return v
}

// AllowsDirection reports whether the policy covers a binding direction:
// "pull", "push", or "both" (which needs both). Any other value is refused.
func (v DocumentSyncPolicyValue) AllowsDirection(direction string) bool {
	switch direction {
	case "pull":
		return v.Pull
	case "push":
		return v.Push
	case "both":
		return v.Pull && v.Push
	}
	return false
}

// NarrowDocumentSync is a spawned child's policy: each direction only when both
// its parent run and its own definition allow it.
func NarrowDocumentSync(parent, own DocumentSyncPolicyValue) DocumentSyncPolicyValue {
	return DocumentSyncPolicyValue{Pull: parent.Pull && own.Pull, Push: parent.Push && own.Push}
}

// Directions is the policy as a document_sync list, for reporting and for the
// spawn record a resume narrows against. Never nil, so "nothing" reads as an
// empty list rather than as an absent field.
func (v DocumentSyncPolicyValue) Directions() []string {
	out := []string{}
	if v.Pull {
		out = append(out, "pull")
	}
	if v.Push {
		out = append(out, "push")
	}
	return out
}
