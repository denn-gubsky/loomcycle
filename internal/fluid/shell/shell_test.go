package shell

import (
	"strings"
	"testing"
)

// The page's three files are served, by their paths and types; anything
// else is no asset, so the route answers it 404.
func TestAsset_ServesThePageAndNothingElse(t *testing.T) {
	for p, want := range map[string]string{
		"/": "text/html", "/index.html": "text/html", "/shell.js": "text/javascript", "/shell.css": "text/css",
	} {
		b, ct, ok := Asset(p)
		if !ok || len(b) == 0 || !strings.HasPrefix(ct, want) {
			t.Errorf("Asset(%q) = %d bytes, %q, %v", p, len(b), ct, ok)
		}
	}
	for _, p := range []string{"/shell.py", "/tree.json", "/../go.mod", "/files/x.png", "/_fluid/tree", "/index.htm"} {
		if _, _, ok := Asset(p); ok {
			t.Errorf("Asset(%q) served something", p)
		}
	}
}

// The page reaches only the core's own paths: its data, its pictures and
// its posts all go to ./_fluid/, and it acts only on the person's gestures.
func TestPage_TalksOnlyToTheCoresPaths(t *testing.T) {
	js, _, _ := Asset("/shell.js")
	src := string(js)
	for _, want := range []string{`"./_fluid/stream"`, `"./_fluid/event"`, `"./_fluid/state"`, `"./_fluid/files/"`, "isTrusted"} {
		if !strings.Contains(src, want) {
			t.Errorf("shell.js lacks %s", want)
		}
	}
	for _, gone := range []string{`"./stream"`, `"./event"`, `"./state"`, `"./files/"`} {
		if strings.Contains(src, gone) {
			t.Errorf("shell.js still reaches %s", gone)
		}
	}
}

// RFC HM P3: the host channel. The page takes a message only from its
// parent and only the two types a client sends, and answers with the four
// it may; nothing a message says is run or parsed as HTML.
func TestPage_HostChannelTakesOnlyItsParentsContext(t *testing.T) {
	js, _, _ := Asset("/shell.js")
	src := string(js)
	for _, want := range []string{
		`e.source !== window.parent`, `d.fluidHost !== 1`, `d.type === "context"`, `d.type === "visibility"`,
		`type: "ready"`, `type: "size"`, `type: "title"`, `type: "attention"`,
		`function cleanTokens(`, `"--lc-" + name`, `url\(|expression\(|@import`, `/^[a-z0-9-]{1,48}$/`,
		`$host\.(locale|color_scheme|width|height|reduced_motion|visible)`, "ResizeObserver",
		// A host-only state post carries no local (the core keeps the
		// stored one); a new tree prunes stale bind keys; a context
		// rebuilds the tree only for a $host key its text names.
		"if (localBound && !viewer) body.local = local", "pruneLocal(tree)", "changed.some((k) => named.has(k))",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("shell.js lacks %s", want)
		}
	}
	for _, gone := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "eval(", "new Function", "document.write", "location.href ="} {
		if strings.Contains(src, gone) {
			t.Errorf("shell.js uses %s", gone)
		}
	}
}

// RFC HR §2, §4: the page takes the stream's data frames, draws each bound
// prop from the data by own keys only, and redraws only the nodes that bind
// (shell_browser_test.go checks it in a browser where there is one). The
// clocks share one timer, and every animation honours reduced motion.
func TestPage_AppliesLiveDataToBoundNodesOnly(t *testing.T) {
	js, _, _ := Asset("/shell.js")
	src := string(js)
	for _, want := range []string{
		`es.addEventListener("data"`, "bound(withHost(node))", "redraw(tree, (n) => readsData(n))",
		"own(cur, t)", `replace(/~1/g, "/").replace(/~0/g, "~")`, `const RESERVED = ["id", "type", "on", "children", "bind", "from"]`,
		"if (reducedMotion() || typeof requestAnimationFrame", "clockTimer = setInterval(tickClocks, 1000)",
		"new Intl.NumberFormat(pageLocale()", `stat: {`, `gauge: {`, `clock: {`, `chart: {`, `table: {`, "if (node.type === \"chart\") return boundChart(node)",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("shell.js lacks %s", want)
		}
	}
}

// The stylesheet reads the fixed set of the client's tokens the Surface
// help lists, each with the shell's own value to fall back on.
func TestPage_StylesheetReadsTheHostTokens(t *testing.T) {
	css, _, _ := Asset("/shell.css")
	src := string(css)
	for _, name := range []string{"accent", "accent-fg", "bg", "fg", "muted", "card", "border", "radius", "font-body", "font-heading"} {
		if !strings.Contains(src, "var(--lc-"+name+",") {
			t.Errorf("shell.css does not read --lc-%s with a fallback", name)
		}
	}
	for _, want := range []string{`[data-theme="dark"]`, `[data-motion="reduce"]`, `:not([data-motion="full"])`} {
		if !strings.Contains(src, want) {
			t.Errorf("shell.css lacks %s", want)
		}
	}
}

// The host channel needs no source beyond the page's own: postMessage is no
// fetch, and tokens are set through the CSSOM. The one frame source is the
// core's own component host (RFC HM Amendment 3), and the one font source
// the core's bundled fonts (Amendment 4, §A4.4). Video and audio come from
// the page's own paths only, never a blob (RFC IR §4.5).
func TestPolicy_StaysTheOwnSourcesOnly(t *testing.T) {
	want := "sandbox allow-scripts; default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data:; font-src 'self'; media-src 'self'; connect-src 'self'; frame-src 'self'; base-uri 'none'; form-action 'none'"
	if Policy != want {
		t.Errorf("Policy = %q", Policy)
	}
}

// A custom component's frame is an opaque origin at the core's component
// host, which carries no credential; the page hears only that frame, on the
// port its ping handed it, and posts what it emits to the component path,
// never the person's.
func TestPage_KeepsCustomComponentsInTheirOwnFrames(t *testing.T) {
	js, _, _ := Asset("/shell.js")
	src := string(js)
	for _, want := range []string{
		`"./_fluid/component-event"`, `"./_fluid/component/"`, `"/v1/fluid/component-host"`,
		`setAttribute("sandbox", "allow-scripts")`, `setAttribute("referrerpolicy", "no-referrer")`,
		"new MessageChannel()", "[ch.port2]", "c.port !== port", "node: id, name: m.name",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("shell.js lacks %s", want)
		}
	}
	if n := strings.Count(src, "contentWindow.postMessage("); n != 1 {
		t.Errorf("shell.js posts to a component frame's window %d times; only the ping may", n)
	}
	if strings.Contains(src, "allow-same-origin") {
		t.Error("shell.js gives a frame allow-same-origin")
	}
	if !strings.Contains(Policy, "frame-src 'self'") {
		t.Error("the page's policy does not let it frame the component host")
	}
	host := string(ComponentHost())
	for _, never := range []string{"fetch(", "XMLHttpRequest", "_fluid/event", "location"} {
		if strings.Contains(host, never) {
			t.Errorf("the component host has %q", never)
		}
	}
	for _, want := range []string{"e.source !== window.parent", "port = e.ports[0]", "port.postMessage(msg)", "URL.createObjectURL", `id="fluid-component"`} {
		if !strings.Contains(host, want) {
			t.Errorf("the component host lacks %q", want)
		}
	}
}

// Each transition kind is drawn its own way, on both paths: view
// transitions (shell.css by data-fl-motion) and the fallback (shell.js).
// Reduced motion is always none; a ghost of a removed node never copies a
// frame or a form name; slide mirrors for dir="rtl". How each looks was
// checked in a browser by hand; this keeps the pieces from going missing.
func TestPage_DrawsEachTransitionKindItsOwnWay(t *testing.T) {
	js, _, _ := Asset("/shell.js")
	src := string(js)
	for _, want := range []string{
		`const KINDS = ["morph", "fade", "slide", "none"]`, `if (kind === "none" || reducedMotion()) return draw();`,
		"de.dataset.flMotion = kind", "staggerEntering(before, ms)", `"::view-transition-new(fl-"`,
		"function flip(", "function whole(", "function ghost(", `querySelectorAll("iframe, video, audio")`, `removeAttribute("name")`,
		"g.inert = true", "restoreFocus(focus)", "focus.kept", "isRTL()",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("shell.js lacks %s", want)
		}
	}
	css, _, _ := Asset("/shell.css")
	style := string(css)
	for _, want := range []string{
		"::view-transition-new(*):only-child", "::view-transition-old(*):only-child",
		`:root[data-fl-motion="fade"]::view-transition-old(fl-surface)`, `:root[data-fl-motion="slide"]::view-transition-new(fl-surface)`,
		`:root[dir="rtl" i][data-fl-motion="slide"]`, "view-transition-name: none !important", ".fl-ghost",
	} {
		if !strings.Contains(style, want) {
			t.Errorf("shell.css lacks %s", want)
		}
	}
}

// The page's sandbox has no allow-forms, so the browser blocks a native
// form submission before its submit event fires: a form must be sent from
// its button's click and from Enter in its fields, never by the browser.
// The form's button is a plain button, so there is no native submission to
// block, and the sandbox stays without forms.
func TestPage_SendsFormsWithoutTheBrowsersSubmission(t *testing.T) {
	if strings.Contains(Policy, "allow-forms") || !strings.Contains(Policy, "form-action 'none'") {
		t.Errorf("the page's policy allows forms: %q", Policy)
	}
	js, _, _ := Asset("/shell.js")
	src := string(js)
	if strings.Contains(src, `type = "submit"`) {
		t.Error("shell.js draws a native submit button, which the sandbox blocks")
	}
	for _, want := range []string{"submit.onclick", "el.onkeydown"} {
		if !strings.Contains(src, want) {
			t.Errorf("shell.js lacks %s: the form is sent from neither its button nor Enter", want)
		}
	}
}

// The page may show a video full screen or picture-in-picture, and nothing
// else a component may not (RFC IR Amendment 1).
func TestPagePermissionsPolicy_AllowsOnlyAVideosViewsToThePageItself(t *testing.T) {
	for _, d := range []string{"fullscreen=()", "picture-in-picture=()"} {
		if n := strings.Count(PermissionsPolicy, d); n != 1 {
			t.Fatalf("PermissionsPolicy names %s %d times", d, n)
		}
	}
	page, component := strings.Split(PagePermissionsPolicy, ", "), strings.Split(PermissionsPolicy, ", ")
	if len(page) != len(component) {
		t.Fatalf("%d directives, want %d", len(page), len(component))
	}
	for i, d := range component {
		switch d {
		case "fullscreen=()":
			d = "fullscreen=(self)"
		case "picture-in-picture=()":
			d = "picture-in-picture=(self)"
		}
		if page[i] != d {
			t.Errorf("directive %q, want %q", page[i], d)
		}
	}
}

// The policy names every feature it denies with an empty allowlist, and
// no feature twice: a typo would leave a feature at its default.
func TestPermissionsPolicy_DeniesEveryFeatureItNames(t *testing.T) {
	seen := map[string]bool{}
	for _, d := range strings.Split(PermissionsPolicy, ", ") {
		name, list, ok := strings.Cut(d, "=")
		if !ok || list != "()" || name == "" || strings.ContainsAny(name, " ;,") {
			t.Errorf("directive %q is not feature=()", d)
		}
		if seen[name] {
			t.Errorf("%s is named twice", name)
		}
		seen[name] = true
	}
	for _, must := range []string{"camera", "microphone", "geolocation", "clipboard-read", "clipboard-write", "payment", "display-capture"} {
		if !seen[must] {
			t.Errorf("the policy does not deny %s", must)
		}
	}
}

// RFC IE §4.2: only the snapshot's page carries the state the shell draws
// as a snapshot. The page served live never does, so a live page never
// enters snapshot mode; a state that could end its element is refused.
func TestShellSnapshot_ModeOnlyFromTheBundlePage(t *testing.T) {
	live, _, _ := Asset("/index.html")
	if strings.Contains(string(live), "fluid-snapshot") {
		t.Fatal("the live page carries the snapshot's element")
	}
	page, err := SnapshotPage([]byte(`{"tree":{"rev":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	s := string(page)
	at := strings.Index(s, `<script type="application/json" id="fluid-snapshot">{"tree":{"rev":1}}</script>`)
	if at < 0 || at > strings.Index(s, `<script src="./shell.js" defer></script>`) {
		t.Errorf("the state is not before the shell's script:\n%s", s)
	}
	if _, err := SnapshotPage([]byte(`{"x":"</script><script>alert(1)</script>"}`)); err == nil {
		t.Error("a state that could end its element was taken")
	}
	js, _, _ := Asset("/shell.js")
	if !strings.Contains(string(js), `document.getElementById("fluid-snapshot")`) || !strings.Contains(string(js), "fl-component-placeholder") {
		t.Error("shell.js lacks its snapshot mode")
	}
	if len(FontNames()) == 0 {
		t.Error("no bundled fonts to send with a snapshot")
	}
}

// A claimed node is told the same to everyone, the claimer included (RFC IH
// §6.7: their own second tap is 409 claimed too): the toast says it is
// taken, never by "someone else", which is false for the claimer.
func TestPage_ClaimedToastIsTrueForTheClaimerToo(t *testing.T) {
	js, _, _ := Asset("/shell.js")
	if strings.Contains(string(js), "Someone else has taken this") {
		t.Errorf("shell.js tells the claimer someone else took their node")
	}
	if !strings.Contains(string(js), `toast("This has already been taken.")`) {
		t.Errorf("shell.js lacks the neutral claimed toast")
	}
}

// PolicyFor names the page's own origins in connect-src for WebKit, which
// matches 'self' against a sandboxed page's opaque origin (RFC IR P0), and
// names nothing but a plain http or https origin: a Host header cannot add
// a directive, a wildcard or a path.
func TestPolicyFor_NamesOnlyPlainOriginsInConnectSrc(t *testing.T) {
	got := PolicyFor("https://Loom.example:8443", "http://loom.example:8443", "https://loom.example:8443", "http://[::1]:8080", "http://127.0.0.1")
	want := strings.Replace(Policy, "connect-src 'self'", "connect-src 'self' https://loom.example:8443 http://loom.example:8443 http://[::1]:8080 http://127.0.0.1", 1)
	if got != want {
		t.Errorf("PolicyFor = %q\nwant %q", got, want)
	}
	for _, bad := range []string{"", "https://", "https://a.example; script-src *", "https://*.example", "https://a.example/path",
		"javascript:alert(1)", "ftp://a.example", "https://a example", "https://a.example:99999x", "'self'", "https://-a.example", "data:"} {
		if got := PolicyFor(bad); got != Policy {
			t.Errorf("PolicyFor(%q) = %q, want the policy unchanged", bad, got)
		}
	}
	if strings.Count(PolicyFor("https://a.example"), "connect-src") != 1 {
		t.Error("PolicyFor wrote a second connect-src")
	}
}
