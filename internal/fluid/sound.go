package fluid

import (
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
)

// The sound node (RFC IR Amendment 2, §11) is drawn as nothing: it holds a
// short sound that an effect names. Its src takes the shapes an audio's
// does; what the file is and how long, the pin checks, and for a file of the
// workspace the route that serves it (media.CheckEffectSound).
const (
	TypeSound = "sound"
	// MaxTreeSounds bounds a tree's sound nodes: the page holds each decoded.
	MaxTreeSounds = 16
)

func checkSoundNode(n *Node) error {
	if !has(n, "src") {
		return invalidf("node %q: a sound needs a src", n.ID)
	}
	if err := checkSourceProp(n, "src", roleSound); err != nil {
		return err
	}
	if has(n, "volume") {
		if err := checkVolume(n.Props["volume"]); err != nil {
			return invalidf("node %q: %v", n.ID, err)
		}
	}
	return textProp(n, "label")
}

type volumeError struct{}

func (volumeError) Error() string { return "volume is a number from 0 to 1" }

func checkVolume(raw json.RawMessage) error {
	var v float64
	if json.Unmarshal(raw, &v) != nil || isNull(raw) || v < 0 || v > 1 {
		return volumeError{}
	}
	return nil
}

// checkSounds holds a tree the agent writes to MaxTreeSounds. was is the
// tree before, as in checkMotions.
func checkSounds(was, root *Node) error {
	if n := countType(root, TypeSound); n > MaxTreeSounds && n > countType(was, TypeSound) {
		return invalidf("the tree has %d sound nodes, over %d", n, MaxTreeSounds)
	}
	return nil
}

// countType is how many nodes of type typ root holds.
func countType(root *Node, typ string) int {
	return countNodes(root, func(n *Node) int {
		if n.Type == typ {
			return 1
		}
		return 0
	})
}

// typeStrings lists field k (SourceFile or SourceMedia) of the src of every
// drawn node of type typ, each once.
func typeStrings(t Tree, typ, k string) []string {
	if t.Root == nil {
		return nil
	}
	var out []string
	walk(t.Root, nil, func(n, _ *Node) bool {
		if n.Type == typ {
			if s := sourceString(n.Props["src"], k); s != "" && !contains(out, s) {
				out = append(out, s)
			}
		}
		return true
	})
	return out
}

// SoundFiles lists the workspace files the drawn tree's sounds name.
func SoundFiles(t Tree) []string { return typeStrings(t, TypeSound, SourceFile) }

// SoundMedia lists the pinned hashes the drawn tree's sounds name.
func SoundMedia(t Tree) []string { return typeStrings(t, TypeSound, SourceMedia) }

// SoundNodes lists the ids of the tree's sound nodes, those its prepared
// reactions would put included.
func SoundNodes(t Tree) []string {
	var out []string
	walkPrepared(t, func(n *Node) {
		if n.Type == TypeSound {
			out = append(out, n.ID)
		}
	}, nil)
	return out
}

// IsSoundType reports whether a sound node plays media of type mt.
func IsSoundType(mt string) bool {
	return oneOf(mt, media.TypeMP3, media.TypeOgg, media.TypeWAV)
}
