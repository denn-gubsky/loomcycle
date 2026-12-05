// Package shell carries the FluidUI page (RFC HM §3, Amendment 2) in the
// binary: index.html, shell.js and shell.css, which the core's exposure
// route serves for a surface. Nothing of a surface's page comes from the
// workspace, so every script in its frame is this package's: a post of the
// person's event is the person's (Amendment 1).
package shell

import (
	"crypto/sha256"
	"embed"
	"encoding/base64"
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
// inline, connections to itself, and frames of the core's own (a custom
// component's host).
const Policy = "sandbox allow-scripts; default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; connect-src 'self'; frame-src 'self'; base-uri 'none'; form-action 'none'"

// componentJS is the custom component host's script (RFC HM §6, Amendment
// 3), inlined into its document so the policy can name it by hash.
//
//go:embed component.js
var componentJS string

var componentHost = []byte("<!doctype html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n" +
	"<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n" +
	"<style>html,body{margin:0;padding:0;background:transparent}</style>\n</head>\n<body>\n" +
	"<div id=\"fluid-component\"></div>\n<script>" + componentJS + "</script>\n</body>\n</html>\n")

// ComponentHost is the document a custom component's frame loads: the same
// for every surface, holding nothing of any of them. The component's source
// reaches it from the surface's page by postMessage.
func ComponentHost() []byte { return componentHost }

// ComponentHostPolicy is the component host's policy: an opaque origin of
// its own, the host script by its hash and the component's module from a
// blob, inline styles and pictures, and no fetch, frame, form or base
// anywhere. What the component draws it draws from its props. CSP does not
// govern WebRTC or DNS prefetch: a component can leak what it holds, which
// is no capability or credential.
var ComponentHostPolicy = func() string {
	sum := sha256.Sum256([]byte(componentJS))
	return "sandbox allow-scripts; default-src 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
		"' blob:; style-src 'unsafe-inline'; img-src data: blob:; font-src data:; media-src data: blob:; " +
		"base-uri 'none'; form-action 'none'"
}()
