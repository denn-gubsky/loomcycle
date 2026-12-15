package workspace

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// OpSurfaceSnapshot draws a FluidUI surface's page in the workspace's
// browser session and returns its picture (RFC IE §4.2). The core sends the
// page whole, as a bundle on the op's input; the session's snapshot driver
// answers every request the page makes from it, so nothing is served on any
// port and the browser reaches no address.
const OpSurfaceSnapshot = "surface_snapshot"

// LabelSurfaceSnapshot is the label a container-engine worker reports when
// its session image carries the browser, python3 and the snapshot driver
// (engine.ImageSnapshotDriver), found at the worker's start as
// LabelBrowser is.
const LabelSurfaceSnapshot = "surface-snapshot"

// The snapshot's bounds (RFC IE §4.1, §4.7).
const (
	// SnapshotTimeout is how long one snapshot may take, the browser's
	// start included; the driver keeps to 40 s of it.
	SnapshotTimeout = 45 * time.Second
	// MaxSnapshotBundle bounds the bundle the core sends: the worker's
	// bound on an op's input.
	MaxSnapshotBundle = 8 << 20
	// MaxSnapshotHeight bounds full_height's whole page, whatever the
	// operator sets.
	MaxSnapshotHeight = 16000
	// MaxSnapshotHeader bounds the driver's report line, the posts its
	// actions caused included.
	MaxSnapshotHeader = 1 << 20
	// MaxSnapshotActions and MaxSnapshotShots bound a snapshot's action
	// list and the pictures its steps take (RFC IE §4.9).
	MaxSnapshotActions = 20
	MaxSnapshotShots   = 4
)

// SurfaceSnapshotArgs are the op's arguments: the viewport, the device
// pixel ratio, and with FullHeight the page's whole height up to MaxHeight.
// The core sends them checked (SnapshotViewport); the worker checks them
// again.
type SurfaceSnapshotArgs struct {
	Width      int  `json:"width"`
	Height     int  `json:"height"`
	Scale      int  `json:"scale"`
	FullHeight bool `json:"full_height"`
	MaxHeight  int  `json:"max_height"`
}

// Check reports whether a's numbers are within the snapshot's bounds.
func (a SurfaceSnapshotArgs) Check() error {
	if _, _, err := ScreenshotViewport(a.Width, a.Height); err != nil || a.Width == 0 || a.Height == 0 {
		return fmt.Errorf("the viewport is 1x1 to %dx%d", ScreenshotMaxWidth, ScreenshotMaxHeight)
	}
	if a.Scale != 1 && a.Scale != 2 {
		return fmt.Errorf("scale is 1 or 2")
	}
	if a.MaxHeight < a.Height || a.MaxHeight > MaxSnapshotHeight {
		return fmt.Errorf("max_height is from the viewport's height to %d", MaxSnapshotHeight)
	}
	return nil
}

// SnapshotBundle is the page a snapshot draws, sent as the op's input: the
// page's address and every file it may load, by path. Posts are paths a
// POST is answered 204 on (the page's intake, which a snapshot keeps).
type SnapshotBundle struct {
	Entry string                  `json:"entry"`
	Files map[string]SnapshotFile `json:"files"`
	Posts []string                `json:"posts,omitempty"`
	// Actions are the steps the driver takes once the page has drawn
	// (RFC IE §4.9), as the core translated them.
	Actions []SnapshotStep `json:"actions,omitempty"`
}

// SnapshotStep is one step for the driver: op is tap, type, clear,
// tap_option, key, wait or shot; or, since RFC HM Amendment 5, pick_option
// (an option of a dropdown's select) or type_date (a date_input's value,
// typed part by part); and, since §A5.4, tap_part (a part of a layout node,
// Text naming it: a tabs' tab at Index, a section's summary or a dialog's
// close). Since §A5.5 and §A5.6, tap_part also reaches a table's row, a
// list item's action and a rating's star (Text row, action or star), the
// one whose key the shell wrote as Match. A driver older than the core
// answers those "invalid", and the step fails as any other would.
type SnapshotStep struct {
	Op   string `json:"op"`
	Node string `json:"node,omitempty"`
	Text string `json:"text,omitempty"`
	// Index is always sent: the driver reads a missing index as none, so
	// omitempty dropped the first option (index 0) and its step failed.
	Index int    `json:"index"`
	Key   string `json:"key,omitempty"`
	MS    int    `json:"ms,omitempty"`
	// Match is the JSON of the key a tap_part's part carries (a row's key,
	// [item key, action] or a star's value); the driver compares it as the
	// page writes it.
	Match string `json:"match,omitempty"`
}

// SnapshotFile is one file of a bundle: its response headers and body
// (base64 in JSON).
type SnapshotFile struct {
	Headers map[string]string `json:"headers"`
	Body    []byte            `json:"body"`
}

// SnapshotReport is the driver's report beside the picture: what the page
// noticed and the errors it hit, and the picture's size in CSS pixels.
type SnapshotReport struct {
	Notices []SnapshotNotice `json:"notices"`
	Errors  []string         `json:"errors"`
	Width   int              `json:"width"`
	Height  int              `json:"height"`
	// Actions is how each step went; Posts what the page posted, with the
	// step that caused it (-1: while it drew); Shots the lengths of the
	// pictures after the line, the step shots first, the final last.
	Actions []SnapshotStepResult `json:"actions,omitempty"`
	Posts   []SnapshotPost       `json:"posts,omitempty"`
	Shots   []int                `json:"shots,omitempty"`
}

// SnapshotStepResult is how one step went.
type SnapshotStepResult struct {
	Step   int    `json:"step"`
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
}

// SnapshotPost is a post the page made in a snapshot, which the driver
// answered and kept.
type SnapshotPost struct {
	Step int    `json:"step"`
	Path string `json:"path"`
	Body string `json:"body"`
}

// SnapshotNotice is one thing the page noticed about its drawing (RFC IE
// §4.3), by the tree's node id.
type SnapshotNotice struct {
	Node string `json:"node"`
	Kind string `json:"kind"`
}

// SurfaceSnapshotResult is the op's answer: the report, the final PNG,
// and the pictures shot steps took, in order.
type SurfaceSnapshotResult struct {
	Report SnapshotReport
	PNG    []byte
	Steps  [][]byte
}

// ParseSnapshotOutput reads the driver's output: one line of JSON (the
// report), a newline, then the PNG. The worker checks it before answering,
// and the core reads it again.
func ParseSnapshotOutput(out []byte) (SurfaceSnapshotResult, error) {
	i := bytes.IndexByte(out, '\n')
	if i < 0 || i > MaxSnapshotHeader {
		return SurfaceSnapshotResult{}, errors.New("no report line")
	}
	var rep SnapshotReport
	if err := json.Unmarshal(out[:i], &rep); err != nil {
		return SurfaceSnapshotResult{}, fmt.Errorf("the report: %w", err)
	}
	rest := out[i+1:]
	if len(rest) > MaxScreenshotBytes {
		return SurfaceSnapshotResult{}, fmt.Errorf("the pictures are over %d MiB", MaxScreenshotBytes>>20)
	}
	lens := rep.Shots
	if len(lens) == 0 {
		lens = []int{len(rest)}
	}
	if len(lens) > MaxSnapshotShots+1 {
		return SurfaceSnapshotResult{}, errors.New("more pictures than a snapshot takes")
	}
	var pics [][]byte
	for _, n := range lens {
		if n <= 0 || n > len(rest) {
			return SurfaceSnapshotResult{}, errors.New("the pictures' lengths do not match")
		}
		pics, rest = append(pics, rest[:n]), rest[n:]
	}
	if len(rest) != 0 {
		return SurfaceSnapshotResult{}, errors.New("the pictures' lengths do not match")
	}
	for _, p := range pics {
		if !bytes.HasPrefix(p, []byte("\x89PNG\r\n\x1a\n")) {
			return SurfaceSnapshotResult{}, errors.New("no PNG after the report")
		}
	}
	return SurfaceSnapshotResult{Report: rep, PNG: pics[len(pics)-1], Steps: pics[:len(pics)-1]}, nil
}
