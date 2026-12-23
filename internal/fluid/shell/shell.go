// Package shell carries the FluidUI page (RFC HM §3, Amendment 2) in the
// binary: index.html, shell.js and shell.css, which the core's exposure
// route serves for a surface. Nothing of a surface's page comes from the
// workspace, so every script in its frame is this package's: a post of the
// person's event is the person's (Amendment 1).
package shell

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"path"
	"regexp"
	"strings"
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

// shellScript is the page's script tag, before which a snapshot's state goes.
const shellScript = `<script src="./shell.js" defer></script>`

// SnapshotPage is the page a surface snapshot draws (RFC IE §4.2): the
// page's own index.html with the surface's state as data, in a script
// element the shell reads instead of opening its stream. The page the core
// serves live never carries it, so a live page never draws as a snapshot.
// state must be JSON as encoding/json writes it, which escapes "<", so it
// cannot end the element; one holding "</" is refused.
func SnapshotPage(state []byte) ([]byte, error) {
	if bytes.Contains(state, []byte("</")) {
		return nil, errors.New("a snapshot's state may not hold \"</\"")
	}
	page, err := files.ReadFile("index.html")
	if err != nil {
		return nil, err
	}
	if !bytes.Contains(page, []byte(shellScript)) {
		return nil, errors.New("the page has no shell script tag")
	}
	data := []byte(`<script type="application/json" id="fluid-snapshot">`)
	data = append(data, state...)
	data = append(data, "</script>\n"+shellScript...)
	return bytes.Replace(page, []byte(shellScript), data, 1), nil
}

// fonts are the bundled font files and their licences (RFC HM Amendment 4,
// §A4.4, D21): six SIL OFL families as variable woff2, subset to Latin,
// Latin Extended and Cyrillic. fonts/README.md says where each came from.
//
//go:embed fonts/*.woff2 fonts/*-OFL.txt
var fonts embed.FS

// FontNames lists the bundled font files (woff2 only, not their licences),
// for a snapshot's bundle (RFC IE §4.2): the page loads them by these
// names under ./_fluid/fonts/.
func FontNames() []string {
	entries, err := fonts.ReadDir("fonts")
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".woff2") {
			out = append(out, e.Name())
		}
	}
	return out
}

// lottie is the library that draws a lottie node (RFC IR §4.9): lottie-web's
// light build, which draws SVG and runs no expressions. lottie/README.md
// says where it came from.
//
//go:embed lottie/*.js lottie/LICENSE.md
var lottie embed.FS

// LottiePlayer is the library's file name, which carries its hash; shell.js
// names it too.
const LottiePlayer = "lottie_light-5.13.0.9588432bec30.js"

// Lottie is the library's file, or its licence, called name, with its
// content type; false for any other name.
func Lottie(name string) ([]byte, string, bool) {
	ct := "text/javascript; charset=utf-8"
	switch name {
	case LottiePlayer:
	case "LICENSE.md":
		ct = "text/plain; charset=utf-8"
	default:
		return nil, "", false
	}
	b, err := lottie.ReadFile("lottie/" + name)
	return b, ct, err == nil
}

// FontCacheControl is how long a browser may keep a font file: a year, never
// in a shared cache. A file's name carries its content's hash, so a new font
// is a new name; private because the frame path's address is a capability.
const FontCacheControl = "private, max-age=31536000, immutable"

// Font is the bundled font file or licence called name (a file name of
// ./_fluid/fonts/, no directory), with its content type; false for any other
// name.
func Font(name string) ([]byte, string, bool) {
	if name == "" || strings.ContainsAny(name, "/\\") {
		return nil, "", false
	}
	var ct string
	switch {
	case strings.HasSuffix(name, ".woff2"):
		ct = "font/woff2"
	case strings.HasSuffix(name, "-OFL.txt"):
		ct = "text/plain; charset=utf-8"
	default:
		return nil, "", false
	}
	b, err := fonts.ReadFile("fonts/" + name)
	if err != nil {
		return nil, "", false
	}
	return b, ct, true
}

// Policy is the page's content security policy, on top of the exposure
// route's sandbox: its own scripts and styles only, pictures from itself or
// inline, video and audio from itself, fonts from itself (the bundled
// ones), connections to itself, and
// frames of the core's own (a custom component's host). frame-src 'self' is
// only the outer bound: the page's script adds a policy of its own that
// allows the component host's exact address (shell.js, "custom
// components"), which the server cannot write here because it does not
// know a reverse proxy's path prefix.
const Policy = "sandbox allow-scripts; default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; font-src 'self'; media-src 'self'; connect-src 'self'; frame-src 'self'; base-uri 'none'; form-action 'none'"

// PolicyFor is Policy with the page's own origins named in connect-src
// beside 'self'. Under the policy's sandbox directive the page has an opaque
// origin, and WebKit (Safari 27.3 measured, RFC IR P0) matches connect-src
// 'self' against that opaque origin rather than the page's address: it
// refuses the tree's EventSource and every fetch to the page's own path,
// while the other 'self' directives still load. Naming the origin
// explicitly lets it connect. Each origin must be scheme://host[:port]
// with scheme http or https; anything else is left out, so a request's
// Host header can never add a directive or a source of its own.
func PolicyFor(origins ...string) string {
	extra := ""
	seen := map[string]bool{}
	for _, o := range origins {
		o = strings.ToLower(o)
		if seen[o] || !pageOrigin.MatchString(o) {
			continue
		}
		seen[o] = true
		extra += " " + o
	}
	if extra == "" {
		return Policy
	}
	return strings.Replace(Policy, "connect-src 'self'", "connect-src 'self'"+extra, 1)
}

// pageOrigin is an origin PolicyFor names: http or https, a DNS name or an
// IP literal, and an optional port; never a path, a wildcard, a quote, a
// space or a separator.
var pageOrigin = regexp.MustCompile(`^https?://([a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*|\[[0-9a-f:.]+\])(:[0-9]{1,5})?$`)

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

// PagePermissionsPolicy is sent with the surface's page: PermissionsPolicy,
// but that the page itself may show a video full screen or in a small
// window of its own (RFC IR Amendment 1). self is not a frame the page
// holds, so a custom component still may not.
var PagePermissionsPolicy = strings.NewReplacer("fullscreen=()", "fullscreen=(self)",
	"picture-in-picture=()", "picture-in-picture=(self)").Replace(PermissionsPolicy)

// PermissionsPolicy is sent with the component host and a snapshot's page:
// neither uses a device, sensor, payment, clipboard or ad feature, so none
// is allowed to it or to a frame it holds. A custom component is the
// agent's own code; a feature it may not ask for cannot be granted to it.
const PermissionsPolicy = "accelerometer=(), attribution-reporting=(), bluetooth=(), browsing-topics=(), camera=(), " +
	"clipboard-read=(), clipboard-write=(), display-capture=(), fullscreen=(), geolocation=(), gyroscope=(), hid=(), " +
	"idle-detection=(), join-ad-interest-group=(), local-fonts=(), magnetometer=(), microphone=(), midi=(), payment=(), picture-in-picture=(), " +
	"publickey-credentials-create=(), publickey-credentials-get=(), run-ad-auction=(), screen-wake-lock=(), serial=(), " +
	"usb=(), web-share=(), xr-spatial-tracking=()"

// ComponentHostPolicy is the component host's policy: an opaque origin of
// its own, the host script by its hash and the component's module from a
// blob, inline styles and pictures, and no fetch, frame, form or base
// anywhere. What the component draws it draws from its props. It blocks
// WebRTC for an engine that enforces the webrtc directive, which none
// tested does (Chrome 158 ignores it); component.js removes WebRTC's
// constructors instead. CSP does not govern preconnect, an explicit
// <link rel=dns-prefetch> or the name a navigation looks up (the host is
// served with DNS prefetch off, which stops only the browser's own
// prefetch, and PermissionsPolicy): a component can leak what it holds in
// the names and addresses it has the browser look up and connect to,
// which is no capability, credential or live data.
var ComponentHostPolicy = func() string {
	sum := sha256.Sum256([]byte(componentJS))
	return "sandbox allow-scripts; default-src 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
		"' blob:; style-src 'unsafe-inline'; img-src data: blob:; font-src data:; media-src data: blob:; " +
		"base-uri 'none'; form-action 'none'; webrtc 'block'"
}()
