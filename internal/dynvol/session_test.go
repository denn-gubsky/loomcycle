package dynvol

import (
	"os"
	"testing"
)

// A session inbox is made under _ephemeral/session/<session_id>, never by a
// session id that is not one segment.
func TestProvisionSessionInbox_DerivesUnderTheSessionsFolder(t *testing.T) {
	root := resolvedTempDir(t)
	path, created, _, err := ProvisionSessionInbox(root, "sess_1", "inbox")
	if err != nil || !created {
		t.Fatalf("provision: created=%v err=%v", created, err)
	}
	if want := DerivedSessionInboxPath(root, "sess_1", "inbox"); path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}
	if fi, err := os.Lstat(path); err != nil || !fi.IsDir() {
		t.Fatalf("not a directory: %v", err)
	}
	for _, bad := range []string{"", "..", "a/b", "a.b", "x\x00"} {
		if _, _, _, err := ProvisionSessionInbox(root, bad, "inbox"); err == nil {
			t.Errorf("session id %q was accepted", bad)
		}
	}
}

// A root run id naming the sessions folder is refused: a purge of that "run"
// would take every chat's files.
func TestProvisionEphemeral_RefusesTheSessionsSegmentAsARunID(t *testing.T) {
	root := resolvedTempDir(t)
	for _, id := range []string{"session", "Session", "SESSION"} {
		if _, _, _, err := ProvisionEphemeral(root, id, "inbox"); err == nil {
			t.Errorf("root run id %q was accepted", id)
		}
	}
}
