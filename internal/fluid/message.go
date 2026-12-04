package fluid

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"
)

// The channels a surface declares on its workspace (RFC HM §1, Amendment
// 2). The core publishes on all three, for the person using the surface.
const (
	// ChannelEvents carries events the tree marked wake.
	ChannelEvents = "events"
	// ChannelInput carries the other events; they wait for the run's next
	// turn.
	ChannelInput = "input"
	// ChannelState keeps the person's latest bound input and host context:
	// one message, replaced.
	ChannelState = "state"
)

// Channels lists them in declaration order.
var Channels = []string{ChannelEvents, ChannelInput, ChannelState}

// Message kinds the shell publishes.
const (
	KindEvent = "event"
	KindReady = "ready"
	KindError = "error"
)

// MaxErrorMessage bounds the text of an error notice.
const MaxErrorMessage = 1000

// Message is what the shell publishes on events and input.
type Message struct {
	Fluid   int             `json:"fluid"`
	Kind    string          `json:"kind"`
	Rev     *int            `json:"rev"`
	Node    string          `json:"node,omitempty"`
	Name    string          `json:"name,omitempty"`
	Value   json.RawMessage `json:"value,omitempty"`
	Message string          `json:"message,omitempty"`
	// Label and ValueLabel are the text the person saw where they acted
	// (EventLabels), so a client can say "You chose: Yes". The core sets
	// them from the stored tree after the event passed CheckMessage; the
	// check refusing labels that are not the tree's is a second guard.
	Label      string `json:"label,omitempty"`
	ValueLabel string `json:"value_label,omitempty"`
}

// CheckMessage checks a message the shell published on a surface channel
// against the surface's current tree. It is the core's check, run before
// the message is stored: everything it refuses never reaches the agent.
func CheckMessage(t Tree, channel string, raw []byte) error {
	if err := strictKeys(raw); err != nil {
		return err
	}
	switch channel {
	case ChannelEvents, ChannelInput:
		return checkEvent(t, channel, raw)
	case ChannelState:
		return checkState(t, raw)
	default:
		return invalidf("%q is not a channel the shell publishes on", channel)
	}
}

func decodeStrict(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return invalidf("message: %v", err)
	}
	return nil
}

func checkEvent(t Tree, channel string, raw []byte) error {
	var m Message
	if err := decodeStrict(raw, &m); err != nil {
		return err
	}
	if m.Fluid != Version {
		return invalidf("fluid must be %d", Version)
	}
	if m.Rev == nil || *m.Rev < 0 || *m.Rev > t.Rev {
		return invalidf("rev must be a revision the surface has had (0..%d)", t.Rev)
	}
	switch m.Kind {
	case KindReady:
		if channel != ChannelInput || m.Node != "" || m.Name != "" || len(m.Value) > 0 || m.Message != "" || m.Label != "" || m.ValueLabel != "" {
			return invalidf("ready goes on input and carries only rev")
		}
		return nil
	case KindError:
		if channel != ChannelInput || m.Node != "" || m.Name != "" || len(m.Value) > 0 || m.Label != "" || m.ValueLabel != "" {
			return invalidf("error goes on input and carries only rev and message")
		}
		if m.Message == "" || utf8.RuneCountInString(m.Message) > MaxErrorMessage {
			return invalidf("an error's message is 1 to %d characters", MaxErrorMessage)
		}
		return nil
	case KindEvent:
	default:
		return invalidf("kind must be event, ready or error")
	}
	if m.Message != "" {
		return invalidf("an event carries no message")
	}
	if t.Root == nil {
		return invalidf("the surface shows no tree")
	}
	n, _ := find(t.Root, m.Node)
	if n == nil {
		return invalidf("no node %q in the tree", m.Node)
	}
	wake := channel == ChannelEvents
	declared, onOtherChannel := false, false
	for _, g := range sortedKeys(n.On) {
		h := n.On[g]
		if h.Event != m.Name {
			continue
		}
		if h.Wake == wake {
			declared = true
			break
		}
		onOtherChannel = true
	}
	if !declared {
		if onOtherChannel {
			return invalidf("node %q's event %q goes on the other channel (its wake flag)", n.ID, m.Name)
		}
		return invalidf("node %q declares no event %q", n.ID, m.Name)
	}
	if err := catalog[n.Type].value(n, m.Value); err != nil {
		return err
	}
	// Labels are the core's to set; one that is there must be the tree's.
	if m.Label != "" || m.ValueLabel != "" {
		if label, valueLabel := EventLabels(t, m.Node, m.Value); m.Label != label || m.ValueLabel != valueLabel {
			return invalidf("node %q: the event's labels are not the tree's", n.ID)
		}
	}
	return nil
}

// State is what the shell keeps on the state channel.
type State struct {
	Fluid int                        `json:"fluid"`
	Rev   *int                       `json:"rev"`
	Local map[string]json.RawMessage `json:"local,omitempty"`
	Host  *Host                      `json:"host,omitempty"`
}

// Host is the display context the client gave the page (RFC HM §7).
type Host struct {
	ColorScheme   string            `json:"color_scheme,omitempty"`
	Locale        string            `json:"locale,omitempty"`
	Width         float64           `json:"width,omitempty"`
	Height        float64           `json:"height,omitempty"`
	ReducedMotion bool              `json:"reduced_motion,omitempty"`
	Visible       *bool             `json:"visible,omitempty"`
	Tokens        map[string]string `json:"tokens,omitempty"`
}

// Bounds of the host context.
const (
	MaxHostString  = 64
	MaxHostTokens  = 64
	MaxTokenLength = 200
)

// checkState checks the shell's state: each local key the bind key of an
// input in the tree, holding a value that input could send; the host
// context within small bounds. The agent reads it with Surface op=state.
func checkState(t Tree, raw []byte) error {
	var s State
	if err := decodeStrict(raw, &s); err != nil {
		return err
	}
	if s.Fluid != Version {
		return invalidf("fluid must be %d", Version)
	}
	if s.Rev == nil || *s.Rev < 0 || *s.Rev > t.Rev {
		return invalidf("rev must be a revision the surface has had (0..%d)", t.Rev)
	}
	if len(s.Local) > 0 {
		if t.Root == nil {
			return invalidf("the surface shows no tree to bind")
		}
		inputs := map[string]*Node{}
		walk(t.Root, nil, func(n, _ *Node) bool {
			if n.Bind != "" {
				inputs[n.Bind] = n
			}
			return true
		})
		for _, k := range sortedKeys(s.Local) {
			in, ok := inputs[k]
			if !ok {
				return invalidf("local key %q is not the bind key of an input", k)
			}
			if err := catalog[in.Type].value(in, s.Local[k]); err != nil {
				return err
			}
		}
	}
	if h := s.Host; h != nil {
		if len(h.ColorScheme) > MaxHostString || len(h.Locale) > MaxHostString {
			return invalidf("host strings are at most %d bytes", MaxHostString)
		}
		if h.Width < 0 || h.Height < 0 {
			return invalidf("host sizes are not negative")
		}
		if len(h.Tokens) > MaxHostTokens {
			return invalidf("host tokens: at most %d", MaxHostTokens)
		}
		for k, v := range h.Tokens {
			if len(k) > MaxHostString || len(v) > MaxTokenLength {
				return invalidf("host token %q is too long", k)
			}
		}
	}
	return nil
}

// ErrNoNode is an event of a node the tree does not have: the page that sent
// it shows an older tree.
var ErrNoNode = errors.New("fluid: no such node")

// EventChannel is the channel an event of node goes on: events when the
// node's on entry for name wakes the agent, input when not. It refuses a
// node the tree lacks (wrapping ErrNoNode) and an event the node does not
// declare. The core's intake uses it to place the person's event (RFC HM
// Amendment 1).
func EventChannel(t Tree, node, name string) (string, error) {
	if t.Root == nil {
		return "", invalidf("the surface shows no tree")
	}
	n, _ := find(t.Root, node)
	if n == nil {
		return "", fmt.Errorf("%w: %q", ErrNoNode, node)
	}
	for _, g := range sortedKeys(n.On) {
		if h := n.On[g]; h.Event == name {
			if h.Wake {
				return ChannelEvents, nil
			}
			return ChannelInput, nil
		}
	}
	return "", invalidf("node %q declares no event %q", node, name)
}
