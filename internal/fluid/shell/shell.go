// Package shell carries the FluidUI shell (RFC HM §3) in the binary: the
// server half (shell.py, python3 and its standard library) and the browser
// half (index.html, shell.js, shell.css) a surface's page is.
//
// The Surface tool writes these files into the workspace under Dir and
// starts the server half as one of the workspace's servers, so the shell
// runs the same on the host and the container engine, and needs nothing
// from the session image but python3 (which the link relay needs already).
// What the shell publishes is checked by the core against the agent's tree
// (internal/workspacelink SurfaceCheck): an agent that edits these files
// in its own workspace changes its own page, never what reaches it.
package shell

import (
	"embed"
	"fmt"
	"io/fs"
	"path"
)

//go:embed shell.py index.html shell.js shell.css
var files embed.FS

// Dir is where the shell's files go in the workspace. The shell keeps its
// tree there too (tree.json).
const Dir = ".fluid"

// DefaultPort is the port a surface's shell listens on unless the agent
// names another.
const DefaultPort = 8790

// Files returns the shell's files by their path in the workspace.
func Files() (map[string]string, error) {
	out := map[string]string{}
	err := fs.WalkDir(files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := files.ReadFile(p)
		if err != nil {
			return err
		}
		out[path.Join(Dir, p)] = string(b)
		return nil
	})
	return out, err
}

// Command is the command line that starts the shell, from the workspace's
// root, listening on port.
func Command(port int) string {
	return fmt.Sprintf("python3 -I %s/shell.py --port %d", Dir, port)
}
