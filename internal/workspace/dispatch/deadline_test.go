package dispatch_test

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
)

// A worker that heartbeats but never answers an exec does not hold the tool
// call until the run ends: the dispatcher cuts the op at the deadline it
// derives from the op's own timeout, with the timeout class.
func TestDo_AnExecNeverAnsweredIsCutAtItsDerivedDeadline(t *testing.T) {
	d, target := core(t, newMemStore(), dispatch.Options{OpDeadlineSlack: 200 * time.Millisecond})
	f := dialFake(t, target, tokAcme)
	f.attach("f1")
	f.heartbeat(100 * time.Millisecond)
	s := f.stream("f1")
	waitFor(t, "the worker", func() bool { return len(d.Workers()) == 1 })

	args, _ := json.Marshal(workspace.ExecArgs{Command: "sleep 1000", TimeoutMS: 100})
	errc := make(chan error, 1)
	start := time.Now()
	go func() {
		// The caller's own bound is far off: it is not what ends the op.
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_, err := d.Do(ctx, acmeID("f1"), dispatch.Request{TenantID: "acme", WorkspaceID: "ws1", Op: workspace.OpExec, Args: args})
		errc <- err
	}()
	if _, err := s.Recv(); err != nil { // the OpStart; never answered
		t.Fatal(err)
	}
	err := <-errc
	if dispatch.ClassOf(err) != workspace.ClassTimeout {
		t.Fatalf("Do = %v (after %s), want the timeout class", err, time.Since(start))
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("the op was cut after %s, want about 300ms", took)
	}
}

// A cell's timeout is read from its input, which still reaches the worker
// whole; a cell never answered is cut at its timeout, its grace and the
// slack.
func TestDo_ACellNeverAnsweredIsCutAndItsInputArrivesWhole(t *testing.T) {
	d, target := core(t, newMemStore(), dispatch.Options{OpDeadlineSlack: 200 * time.Millisecond})
	f := dialFake(t, target, tokAcme)
	f.attach("f1")
	f.heartbeat(100 * time.Millisecond)
	s := f.stream("f1")
	waitFor(t, "the worker", func() bool { return len(d.Workers()) == 1 })

	in, _ := json.Marshal(workspace.RunCellArgs{Code: "while True: pass", Kernel: "python", TimeoutMS: 100, GraceMS: 100})
	errc := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_, err := d.Do(ctx, acmeID("f1"), dispatch.Request{TenantID: "acme", WorkspaceID: "ws1", Op: workspace.OpRunCell, Input: bytes.NewReader(in)})
		errc <- err
	}()
	var got []byte
	for {
		m, err := s.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if c := m.GetInput(); c != nil {
			got = append(got, c.GetData()...)
		}
		if m.GetInputEnd() != nil {
			break
		}
	}
	if !bytes.Equal(got, in) {
		t.Fatalf("the worker received %q, want %q", got, in)
	}
	if err := <-errc; dispatch.ClassOf(err) != workspace.ClassTimeout {
		t.Fatalf("Do = %v, want the timeout class", err)
	}
}

// opsBoundedByTheirCaller are the ops whose deadline the dispatcher does not
// derive, each with why. A new op lands in neither list and fails
// TestOps_EachOpDeclaresATimeoutOrIsBoundedByItsCaller: its author decides.
var opsBoundedByTheirCaller = map[string]string{
	"open": "short file-system op", "remove": "short file-system op", "status": "short file-system op",
	"read": "short file-system op", "write": "short file-system op", "edit": "short file-system op",
	"glob": "short file-system op", "grep": "short file-system op", "fstat": "short file-system op",
	"fls": "short file-system op", "mkdir": "short file-system op", "fremove": "short file-system op",
	"get": "a stream sized by the file", "put": "a stream sized by the file",
	"stage": "short file-system op", "commit": "short file-system op", "discard": "short file-system op",
	"copy_local":      "a copy sized by the files",
	"convert_extract": "the conversion child's own job timeout", "convert_unpack": "the conversion child's own job timeout",
	"convert_render_html": "the conversion child's own job timeout", "convert_rasterize": "the conversion child's own job timeout",
	"convert_media": "the conversion child's own job timeout", "md_splice": "the conversion child's own job timeout",
	"reset_kernel": "short", "checkpoint": "sized by the workspace", "restore": "sized by the workspace",
	"checkpoints": "short", "delete_checkpoint": "short", "fork": "sized by the workspace",
	"template_pack": "sized by the workspace", "template_put": "a stream sized by the template", "template_open": "sized by the template",
	"park":             "short",
	"git_fetch_mirror": "the caller's git timeout (lifecycle)", "git_open": "the caller's git timeout (lifecycle)",
	"git_fetch": "the caller's git timeout (lifecycle)", "git_pull": "the caller's git timeout (lifecycle)",
	"git_push": "the caller's git timeout (lifecycle)", "git_local": "the caller's git timeout (lifecycle)",
	"git_adopt":    "the caller's git timeout (lifecycle)",
	"server_start": "short", "server_stop": "short", "server_logs": "short",
	"tunnel": "long-lived by design; ends with its caller or its far side",
}

// workspaceOps are the op names package workspace declares: every string
// constant whose name starts with Op.
func workspaceOps(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob("../*.go")
	if err != nil {
		t.Fatal(err)
	}
	ops := map[string]string{}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if !strings.HasPrefix(name.Name, "Op") || i >= len(vs.Values) {
						continue
					}
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						v, _ := strconv.Unquote(lit.Value)
						ops[name.Name] = v
					}
				}
			}
		}
	}
	if len(ops) < 40 {
		t.Fatalf("found %d workspace ops; the census lost its source", len(ops))
	}
	return ops
}

// Every workspace op either declares a timeout the dispatcher derives its
// deadline from (G-5) or is named here as bounded by its caller, with why.
func TestOps_EachOpDeclaresATimeoutOrIsBoundedByItsCaller(t *testing.T) {
	for name, op := range workspaceOps(t) {
		declared := dispatch.DeclaresTimeout(op)
		_, byCaller := opsBoundedByTheirCaller[op]
		switch {
		case declared && byCaller:
			t.Errorf("%s (%q) declares a timeout and is listed as bounded by its caller", name, op)
		case !declared && !byCaller:
			t.Errorf("%s (%q): give it a declared timeout in dispatch.declaredTimeouts, or list why its caller bounds it", name, op)
		}
	}
}
