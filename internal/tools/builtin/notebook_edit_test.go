package builtin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// nbCtx attaches a default rw volume rooted at root, the standard ctx the
// NotebookEdit tests run under (RFC AH Phase 3: file tools require a bound
// volume).
func nbCtx(root string) context.Context {
	return ctxWith(tools.VolumeBinding{Name: "default", Root: root, Default: true})
}

// fixtureNotebook is a 2-cell .ipynb file used by every test.
const fixtureNotebook = `{
 "cells": [
  {"id": "aaaaaaaa", "cell_type": "code", "source": ["print(1)\n"], "outputs": [], "execution_count": null},
  {"id": "bbbbbbbb", "cell_type": "markdown", "source": ["# heading\n"]}
 ],
 "metadata": {"kernelspec": {"name": "python3"}},
 "nbformat": 4,
 "nbformat_minor": 5
}
`

func writeFixture(t *testing.T) (root, file string) {
	t.Helper()
	root = t.TempDir()
	file = filepath.Join(root, "nb.ipynb")
	if err := os.WriteFile(file, []byte(fixtureNotebook), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, file
}

// readNB reparses the file off disk for assertions.
func readNB(t *testing.T, path string) notebook {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var nb notebook
	if err := json.Unmarshal(raw, &nb); err != nil {
		t.Fatalf("parse-back: %v\nraw:\n%s", err, raw)
	}
	return nb
}

// Every cell of the result is compared, so a cell the call did not name must
// come out as it went in, and no temporary file may be left beside the
// notebook.
func TestNotebookEdit_Cells(t *testing.T) {
	code := [3]string{"aaaaaaaa", "code", "print(1)\n"}
	heading := [3]string{"bbbbbbbb", "markdown", "# heading\n"}
	for _, tc := range []struct {
		rule, call string
		want       [][3]string // id, cell_type, source; id "" is a minted one
	}{
		{"replace changes the named cell's source", `{"file_path":"nb.ipynb","cell_id":"aaaaaaaa","source":"print(42)","mode":"replace"}`,
			[][3]string{{"aaaaaaaa", "code", "print(42)"}, heading}},
		{"insert goes after the named cell, code by default", `{"file_path":"nb.ipynb","cell_id":"aaaaaaaa","source":"y = 2","mode":"insert"}`,
			[][3]string{code, {"", "code", "y = 2"}, heading}},
		{"insert without a cell_id goes first", `{"file_path":"nb.ipynb","source":"top","cell_type":"markdown","mode":"insert"}`,
			[][3]string{{"", "markdown", "top"}, code, heading}},
		{"delete removes the named cell", `{"file_path":"nb.ipynb","cell_id":"aaaaaaaa","mode":"delete"}`,
			[][3]string{heading}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			root, file := writeFixture(t)
			if res := execDef(t, &NotebookEdit{}, nbCtx(root), tc.call); res.IsError {
				t.Fatalf("refused: %s", res.Text)
			}
			nb := readNB(t, file)
			if len(nb.Cells) != len(tc.want) {
				t.Fatalf("%d cells, want %d: %+v", len(nb.Cells), len(tc.want), nb.Cells)
			}
			for i, want := range tc.want {
				c := nb.Cells[i]
				if want[0] == "" && c.ID != "" && c.ID != code[0] && c.ID != heading[0] {
					want[0] = c.ID
				}
				if got := [3]string{c.ID, c.CellType, strings.Join(c.Source, "")}; got != want {
					t.Errorf("cell %d = %q, want %q", i, got, want)
				}
			}
			if nb.NBFormat != 4 || nb.NBFormatMinor != 5 {
				t.Errorf("notebook header changed: %v / %v", nb.NBFormat, nb.NBFormatMinor)
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
				t.Errorf("the directory holds %v (err %v), want only the notebook", entries, err)
			}
		})
	}
}

// The size limit admits a notebook of exactly that many bytes and refuses one
// byte more. What a file that grows after its size is taken does is tested on
// fsops.ReadWhole, which does the reading.
func TestNotebookEdit_SizeLimitIsInclusive(t *testing.T) {
	root, file := writeFixture(t)
	// Padded with whitespace, so the smaller notebook written back is well
	// inside the limit too.
	body := fixtureNotebook + strings.Repeat(" ", 1000)
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	in := json.RawMessage(`{"file_path":"nb.ipynb","cell_id":"aaaaaaaa","mode":"delete"}`)

	res, _ := (&NotebookEdit{MaxBytes: int64(len(body)) - 1}).Execute(nbCtx(root), in)
	if !res.IsError || !strings.Contains(res.Text, "notebook exceeds") {
		t.Errorf("one byte over the limit = %q, want a refusal", res.Text)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != body {
		t.Errorf("the refused notebook was changed (%v)", err)
	}
	if res, _ = (&NotebookEdit{MaxBytes: int64(len(body))}).Execute(nbCtx(root), in); res.IsError {
		t.Errorf("at the limit: %s", res.Text)
	}
}

func TestNotebookEdit_Refusals(t *testing.T) {
	root, file := writeFixture(t)
	must(t, os.WriteFile(filepath.Join(root, "bad.ipynb"), []byte("{not json"), 0o644))
	// A real notebook outside the volume, so the refusal is for where it is
	// and not because it does not exist.
	outside := filepath.Join(t.TempDir(), "off-limits.ipynb")
	must(t, os.WriteFile(outside, []byte(fixtureNotebook), 0o644))

	wantCallsRefused(t, &NotebookEdit{}, nbCtx(root), []refusedCall{
		{"a cell that is not there", `{"file_path":"nb.ipynb","cell_id":"nonexistent","source":"x","mode":"replace"}`, `cell "nonexistent" not found`},
		{"a file that is not JSON", `{"file_path":"bad.ipynb","cell_id":"x","source":"y","mode":"replace"}`, "invalid notebook JSON"},
		{"a file that is not a notebook", `{"file_path":"file.txt","cell_id":"x","source":"y","mode":"replace"}`, "must end in .ipynb"},
		{"a path outside the volume", `{"file_path":"` + outside + `","cell_id":"aaaaaaaa","source":"y","mode":"replace"}`, "escapes the volume"},
	})
	// RFC AH Phase 3: an agent bound to no volume must refuse
	// (sandbox-by-default; the legacy LOOMCYCLE_WRITE_ROOT jail is gone).
	wantCallsRefused(t, &NotebookEdit{}, context.Background(), []refusedCall{
		{"no volume bound", `{"file_path":"x.ipynb","cell_id":"y","source":"z","mode":"replace"}`, "no filesystem volume available"},
	})
	wantFile(t, file, fixtureNotebook)
	wantFile(t, outside, fixtureNotebook)
}

// Regression: replacing a markdown cell with cell_type=code must
// seed the required `outputs: []` and `execution_count: null` fields.
// Without this, the resulting .ipynb is spec-invalid (Jupyter requires
// both keys on code cells).
func TestNotebookEdit_PromoteToCodeSeedsRequiredFields(t *testing.T) {
	root, file := writeFixture(t)
	n := &NotebookEdit{}
	// bbbbbbbb is the markdown cell in the fixture. Promote to code.
	res, _ := n.Execute(nbCtx(root), json.RawMessage(`{"file_path":"nb.ipynb","cell_id":"bbbbbbbb","source":"x = 1","cell_type":"code","mode":"replace"}`))
	if res.IsError {
		t.Fatalf("promote-to-code: %s", res.Text)
	}
	// Parse the raw file back so we can assert on the on-disk shape
	// (the typed `notebook` struct can't distinguish missing keys from
	// nil RawMessage).
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var disk map[string]any
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatal(err)
	}
	cells, _ := disk["cells"].([]any)
	if len(cells) != 2 {
		t.Fatalf("cell count: %d", len(cells))
	}
	promoted, _ := cells[1].(map[string]any)
	if promoted["cell_type"] != "code" {
		t.Errorf("cell_type not promoted: %v", promoted["cell_type"])
	}
	if _, has := promoted["outputs"]; !has {
		t.Errorf("promoted code cell missing required 'outputs' key: %v", promoted)
	}
	if _, has := promoted["execution_count"]; !has {
		t.Errorf("promoted code cell missing required 'execution_count' key: %v", promoted)
	}
}
