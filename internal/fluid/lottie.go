package fluid

import (
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
)

// The lottie node (RFC IR §4.9) draws a Lottie animation. Its src takes the
// shapes an image's does. What the file holds the pin checks and, for a file
// of the workspace, the route that serves it: either way the page is given
// only what media.CheckLottie built.
const (
	TypeLottie = "lottie"
	// MaxTreeLotties bounds a tree's lottie nodes: the page draws each anew
	// for every frame.
	MaxTreeLotties = 12
	// The bounds of a speed, 1 being the file's own.
	minLottieSpeed = 0.1
	maxLottieSpeed = 10
)

var lottieTypes = map[string]string{".json": media.TypeLottie, ".lottie": media.TypeLottie}

// LottieFile reports whether rel names a workspace file a lottie node may
// draw.
func LottieFile(rel string) bool { return workspaceFile(rel, lottieTypes) }

func checkLottieNode(n *Node) error {
	if !has(n, "src") {
		return invalidf("node %q: a lottie needs a src", n.ID)
	}
	if err := checkSourceProp(n, "src", roleLottie); err != nil {
		return err
	}
	for _, k := range []string{"autoplay", "loop"} {
		var b bool
		if has(n, k) && json.Unmarshal(n.Props[k], &b) != nil {
			return invalidf("node %q: %s must be a boolean", n.ID, k)
		}
	}
	if has(n, "speed") {
		var f float64
		if json.Unmarshal(n.Props["speed"], &f) != nil || !lottieSpeed(f) {
			return invalidf("node %q: %v", n.ID, speedError{})
		}
	}
	for k, words := range map[string][]string{"fit": imageFits, "aspect": imageAspects, "width": imageWidths} {
		if err := enumProp(n, k, words...); err != nil {
			return err
		}
	}
	return textProp(n, "label")
}

type speedError struct{}

func (speedError) Error() string { return "speed is a number from 0.1 to 10" }

func lottieSpeed(f float64) bool { return f >= minLottieSpeed && f <= maxLottieSpeed }

// checkLotties holds a tree the agent writes to MaxTreeLotties. was is the
// tree before, as in checkMotions.
func checkLotties(was, root *Node) error {
	if n := countType(root, TypeLottie); n > MaxTreeLotties && n > countType(was, TypeLottie) {
		return invalidf("the tree has %d lottie nodes, over %d", n, MaxTreeLotties)
	}
	return nil
}

// LottieFiles lists the workspace files the drawn tree's animations name.
func LottieFiles(t Tree) []string { return typeStrings(t, TypeLottie, SourceFile) }

// LottieMedia lists the pinned hashes the drawn tree's animations name.
func LottieMedia(t Tree) []string { return typeStrings(t, TypeLottie, SourceMedia) }

// IsLottie is whether node id of t is a lottie node, whose only gesture is
// complete.
func IsLottie(t Tree, id string) bool {
	n := FindNode(t, id)
	return n != nil && n.Type == "lottie"
}
