// Package shell carries the FluidUI page (RFC HM §3, Amendment 2) in the
// binary: index.html, shell.js and shell.css, which the core's exposure
// route serves for a surface. Nothing of a surface's page comes from the
// workspace, so every script in its frame is this package's: a post of the
// person's event is the person's (Amendment 1).
package shell

import (
	"embed"
	"path"
)

//go:embed index.html shell.js shell.css
var files embed.FS

// assets maps a path the page asks for to its file and type.
var assets = map[string]struct{ file, contentType string }{
	"/":           {"index.html", "text/html; charset=utf-8"},
	"/index.html": {"index.html", "text/html; charset=utf-8"},
	"/shell.js":   {"shell.js", "text/javascript; charset=utf-8"},
	"/shell.css":  {"shell.css", "text/css; charset=utf-8"},
}

// Asset is the page's file at p (a path of the page, from "/"), with its
// content type; false for any other path.
func Asset(p string) ([]byte, string, bool) {
	a, ok := assets[path.Clean("/"+p)]
	if !ok {
		return nil, "", false
	}
	b, err := files.ReadFile(a.file)
	if err != nil {
		return nil, "", false
	}
	return b, a.contentType, true
}

// Policy is the page's content security policy, on top of the exposure
// route's sandbox: its own scripts and styles only, pictures from itself or
// inline, connections to itself.
const Policy = "sandbox allow-scripts; default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'"
