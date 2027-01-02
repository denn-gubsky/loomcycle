package builtin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// ctxWith attaches an ACTIVE VolumePolicy with the given bindings to a fresh
// ctx. (Active=true is what puts the file tools on the volume path; an inactive
// policy would fall back to the construction-time Root — the legacy jail.)
func ctxWith(bindings ...tools.VolumeBinding) context.Context {
	return tools.WithRunPolicy(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunPolicy{Volumes: tools.VolumePolicyValue{Active: true, Bindings: bindings}})
}

// realDir EvalSymlinks's a fresh temp dir so a /var→/private/var (macOS) root
// matches the resolved paths the tools return.
func realDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A ro volume refuses every tool that writes, and the files stay as they were.
func TestWritingTools_NeedAReadWriteVolume(t *testing.T) {
	for _, tc := range []struct {
		tool       tools.Tool
		file, call string
		after      string // what the file holds after the call on a rw volume
	}{
		{&Write{}, "out.txt", `{"path":"out.txt","content":"hi","volume":"work"}`, "hi"},
		{&Edit{}, "f.txt", `{"path":"f.txt","old_string":"aaa","new_string":"bbb","volume":"work"}`, "bbb"},
		{&NotebookEdit{}, "nb.ipynb", `{"file_path":"nb.ipynb","cell_id":"aaaaaaaa","source":"x=2","mode":"replace","volume":"work"}`, ""},
	} {
		t.Run(tc.tool.Name(), func(t *testing.T) {
			root := realDir(t)
			before := map[string]string{"out.txt": "", "f.txt": "aaa", "nb.ipynb": fixtureNotebook}
			for name, content := range before {
				if content != "" {
					must(t, os.WriteFile(filepath.Join(root, name), []byte(content), 0o644))
				}
			}
			ro := ctxWith(tools.VolumeBinding{Name: "work", Root: root, ReadOnly: true, Default: true})
			wantRefused(t, execDef(t, tc.tool, ro, tc.call), "on a ro volume", `volume "work" is read-only`)
			for name, content := range before {
				wantFile(t, filepath.Join(root, name), content)
			}

			rw := ctxWith(tools.VolumeBinding{Name: "work", Root: root, Default: true})
			if res := execDef(t, tc.tool, rw, tc.call); res.IsError {
				t.Fatalf("on a rw volume: %s", res.Text)
			}
			if tc.after != "" { // notebook_edit_test.go checks the cells
				wantFile(t, filepath.Join(root, tc.file), tc.after)
			}
		})
	}
}

// Which volume a call reads: the one it names, else the default, else the only
// one the agent has. The refusals list the volumes there are to choose from.
func TestRead_VolumeTheCallResolvesTo(t *testing.T) {
	base := realDir(t)
	for _, v := range []string{"vol-a", "vol-b"} {
		must(t, os.MkdirAll(filepath.Join(base, v), 0o755))
		must(t, os.WriteFile(filepath.Join(base, v, "x.txt"), []byte("from "+v), 0o644))
	}
	a := tools.VolumeBinding{Name: "vol-a", Root: filepath.Join(base, "vol-a")}
	b := tools.VolumeBinding{Name: "vol-b", Root: filepath.Join(base, "vol-b")}
	def := func(v tools.VolumeBinding) tools.VolumeBinding { v.Default = true; return v }
	ro := func(v tools.VolumeBinding) tools.VolumeBinding { v.ReadOnly = true; return v }

	for _, tc := range []struct {
		rule string
		ctx  context.Context
		call string
		want string // the content; empty when refused
		says []string
	}{
		{"the named one, not the default", ctxWith(def(a), b), `{"path":"x.txt","volume":"vol-b"}`, "from vol-b", nil},
		{"the default when none is named", ctxWith(a, def(b)), `{"path":"x.txt"}`, "from vol-b", nil},
		{"the only one, without a default flag", ctxWith(a), `{"path":"x.txt"}`, "from vol-a", nil},
		{"a read-only one", ctxWith(ro(def(a))), `{"path":"x.txt","volume":"vol-a"}`, "from vol-a", nil},

		{".. does not reach another volume", ctxWith(def(a), b), `{"path":"../vol-b/x.txt","volume":"vol-a"}`, "", []string{"escapes the volume"}},
		{"several and no default", ctxWith(a, b), `{"path":"x.txt"}`, "", []string{"no volume specified", "vol-a", "vol-b"}},
		{"one the agent is not bound to", ctxWith(def(a)), `{"path":"x.txt","volume":"secrets"}`, "", []string{`not bound to volume "secrets"`, "vol-a"}},

		// RFC AH Phase 3: sandbox-by-default, the legacy fallback root is
		// gone. The one-word difference between these two refusals ("is")
		// tells their branches apart; don't unify them.
		{"no volume policy at all", context.Background(), string(mustMarshal(t, map[string]string{"path": filepath.Join(a.Root, "x.txt")})), "", []string{"no filesystem volume available"}},
		// A sub-agent that shares none of its parent's volumes.
		{"an active policy without bindings", ctxWith(), string(mustMarshal(t, map[string]string{"path": filepath.Join(a.Root, "x.txt")})), "", []string{"no filesystem volume is available"}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			res := execDef(t, &Read{}, tc.ctx, tc.call)
			if tc.want == "" {
				wantRefused(t, res, tc.call, tc.says...)
			} else if res.IsError || res.Text != tc.want {
				t.Errorf("error %v, text %q, want %q", res.IsError, res.Text, tc.want)
			}
		})
	}
}

// Context op=self reports the bound-volume list (name/mode/default) when
// a VolumePolicy is on ctx — so a bound agent can introspect exactly which
// volumes it may touch and which verb each allows.
func TestContextSelf_ReportsBoundVolumes(t *testing.T) {
	tool, ctx := contextFixture(t)
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Volumes = tools.VolumePolicyValue{Active: true, Bindings: []tools.VolumeBinding{
			{Name: "work", Root: "/work/a", Default: true},
			{Name: "ref", Root: "/work/ref", ReadOnly: true},
		}}
	})
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"self"}`))
	if res.IsError {
		t.Fatalf("self: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	if _, ok := out["sandbox"]; ok {
		t.Error("a bound agent should report `volumes`, not the legacy `sandbox` block")
	}
	vols, ok := out["volumes"].(map[string]any)
	if !ok {
		t.Fatalf("volumes = %v (%T), want an object", out["volumes"], out["volumes"])
	}
	bindings, ok := vols["bindings"].([]any)
	if !ok || len(bindings) != 2 {
		t.Fatalf("volumes.bindings = %v, want 2 entries", vols["bindings"])
	}
	first := bindings[0].(map[string]any)
	if first["name"] != "work" || first["mode"] != "rw" || first["default"] != true {
		t.Errorf("first binding = %v, want work/rw/default", first)
	}
	second := bindings[1].(map[string]any)
	if second["name"] != "ref" || second["mode"] != "ro" {
		t.Errorf("second binding = %v, want ref/ro", second)
	}
}
