package http

// workspace_fluid_component.go — a FluidUI surface's custom components (RFC
// HM §6, Amendment 3).
//
// A node of type x-<name> is drawn by the agent's own code, the workspace's
// file components/<name>.js, in a frame of its own inside the surface's
// page. Three things keep that code from passing as the person:
//
//   - The frame's document is the core's component host, served from an
//     address with no credential in it (/v1/fluid/component-host), in an
//     opaque origin of its own, under a policy that allows no fetch, frame
//     or form, with X-DNS-Prefetch-Control off and every browser feature
//     denied, and with WebRTC removed by its script (CSP does not govern
//     preconnect or DNS lookups: a component can leak its own props and
//     what the person types into it, never a capability, since it holds
//     none). The page tears down a frame that no longer answers its
//     per-load ping: one that navigated away.
//     The surface's page fetches the component's file through its own,
//     authenticated, address and hands the source to the frame by
//     postMessage; the frame loads it from a blob. So the component never
//     holds the page's frame capability, which is what authenticates a post
//     to ./_fluid/event as the person's.
//   - Its events reach the core on their own path, ./_fluid/component-event,
//     and are published as wsspec.ComponentPublisher: a listener's delivery
//     says component, never person.
//   - ./_fluid/event refuses an event of an x- node: the core's page never
//     posts one there, so one arriving there is not the page's.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

const (
	// fluidComponentPath serves a component's file: ./_fluid/component/<name>.js.
	fluidComponentPath = "/_fluid/component/"
	// fluidComponentEventPath takes what a component emitted.
	fluidComponentEventPath = "/_fluid/component-event"
	// fluidComponentHostRoute is the component host: the same document for
	// every surface, with no credential in its address.
	fluidComponentHostRoute = "/v1/fluid/component-host"
	// fluidMaxComponent bounds a component's file.
	fluidMaxComponent = 512 << 10
	// fluidComponentFilePolicy keeps a component's file from acting as a
	// document if it is opened on its own.
	fluidComponentFilePolicy = "sandbox; default-src 'none'"
)

// handleFluidComponentHost serves the component host. It holds nothing of
// any surface or user (the component's source arrives by postMessage), so it
// is served to anyone, as /healthz is.
func handleFluidComponentHost(w http.ResponseWriter, r *http.Request) {
	b := shell.ComponentHost()
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", shell.ComponentHostPolicy)
	// It exists to be framed: securityHeaders' DENY would refuse every
	// component's frame. No frame-ancestors either: the page that frames
	// it runs in an opaque origin, which no source expression matches
	// (setFrameHeaders, for the same reason).
	h.Del("X-Frame-Options")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	// A component's markup could ask the browser to resolve a name in
	// advance (<link rel=dns-prefetch>), which no content security policy
	// governs: the name could carry what the component holds.
	h.Set("X-DNS-Prefetch-Control", "off")
	h.Set("Permissions-Policy", shell.PermissionsPolicy)
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(b)
	}
}

// fluidComponentScript serves components/<name>.js of the workspace, for a
// component the surface's tree draws: a well-formed name, nothing past the
// bound, read through the workspace's worker. The page reads it with fetch
// and hands it to the component's frame; served as JavaScript, never as a
// document.
func fluidComponentScript(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, escaped string) {
	file, err := url.PathUnescape(escaped)
	name, isJS := strings.CutSuffix(file, ".js")
	if err != nil || !isJS || !fluid.ValidComponentName(name) {
		http.Error(w, "no such component", http.StatusNotFound)
		return
	}
	tree, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil || !fluid.UsesComponent(tree, name) {
		http.Error(w, "no such component", http.StatusNotFound)
		return
	}
	reader, ok := x.x.(pictureReader)
	if !ok {
		http.Error(w, "no such component", http.StatusNotFound)
		return
	}
	var buf bytes.Buffer
	if _, err := reader.GetFileRow(r.Context(), row, workspace.GetArgs{Path: "components/" + name + ".js"}, &buf, fluidMaxComponent); err != nil {
		http.Error(w, "no such component", http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/javascript; charset=utf-8")
	h.Set("Content-Security-Policy", fluidComponentFilePolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		// #nosec G705 -- the workspace's component file, served as JavaScript with nosniff and a sandbox policy; the page runs it only inside the component's own opaque frame
		_, _ = w.Write(buf.Bytes())
	}
}

// fluidComponentMessage builds the message of an event a component emitted,
// {node, name, value?}: the node must be a custom component that declares
// the event in its on, the value within the component bound (RFC HM §5).
func fluidComponentMessage(tree fluid.Tree, raw []byte) (string, []byte, error) {
	var in struct {
		Node  string          `json:"node"`
		Name  string          `json:"name"`
		Value json.RawMessage `json:"value,omitempty"`
	}
	if err := decodeFluidStrict(raw, &in); err != nil {
		return "", nil, err
	}
	_, custom, err := fluid.NodeComponent(tree, in.Node)
	if err != nil {
		return "", nil, err
	}
	if !custom {
		return "", nil, errFluidNotComponent
	}
	return fluid.EventMessage(tree, in.Node, in.Name, in.Value, "")
}
