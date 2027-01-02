package builtin

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func TestEdit_ReplacesTheText(t *testing.T) {
	for _, tc := range []struct {
		rule, before, old, new string
		all                    bool
		after, says            string
	}{
		{"the one occurrence", "hello world", "world", "earth", false, "hello earth", "1 replacement"},
		{"replace_all takes every occurrence", "foo foo foo", "foo", "bar", true, "bar bar bar", "3 replacements"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			root := realDir(t)
			target := filepath.Join(root, "f.txt")
			must(t, os.WriteFile(target, []byte(tc.before), 0o600))
			in := mustMarshal(t, map[string]any{"path": target, "old_string": tc.old, "new_string": tc.new, "replace_all": tc.all})
			wantInText(t, execDef(t, &Edit{}, globCtx(root), string(in)), []string{tc.says}, nil)
			wantFile(t, target, tc.after)
		})
	}
}

// A refused edit leaves the file as it was.
func TestEdit_Refusals(t *testing.T) {
	for _, tc := range []struct {
		rule, before, old, new string
		maxBytes               int64
		mentions               string
	}{
		{"the text is not there", "hello world", "missing", "x", 0, "not found"},
		// Mirrors Claude Code's Edit semantics: the model can fix it by
		// widening the context, instead of overwriting every match by accident.
		{"the text occurs more than once", "foo foo foo", "foo", "bar", 0, "occurs 3 times"},
		{"old and new are the same", "same", "same", "same", 0, "must differ"},
		{"the file is over the size limit", "0123456789ABCDEF", "0", "X", 8, "exceeds"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			root := realDir(t)
			target := filepath.Join(root, "f.txt")
			must(t, os.WriteFile(target, []byte(tc.before), 0o600))
			in := mustMarshal(t, map[string]string{"path": target, "old_string": tc.old, "new_string": tc.new})
			wantRefused(t, execDef(t, &Edit{MaxBytes: tc.maxBytes}, globCtx(root), string(in)), tc.rule, tc.mentions)
			wantFile(t, target, tc.before)
		})
	}
	wantCallsRefused(t, &Edit{}, context.Background(), []refusedCall{
		{"no volume bound", `{"path":"/tmp/x","old_string":"a","new_string":"b"}`, "no filesystem volume available"},
	})
}

func TestEditRejectsSymlinkEscape(t *testing.T) {
	root := realDir(t)
	secret := filepath.Join(realDir(t), "secret.txt")
	must(t, os.WriteFile(secret, []byte("CLASSIFIED"), 0o600))
	link := filepath.Join(root, "link.txt")
	must(t, os.Symlink(secret, link))

	in := mustMarshal(t, map[string]string{"path": link, "old_string": "CLASSIFIED", "new_string": "OPEN"})
	ctx := ctxWith(tools.VolumeBinding{Name: "default", Root: root, Default: true})
	wantRefused(t, execDef(t, &Edit{}, ctx, string(in)), "an edit through the link", "leads outside the volume")
	wantFile(t, secret, "CLASSIFIED")
}
