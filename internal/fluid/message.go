package fluid

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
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

// Message kinds the shell publishes. There is no "ready": op=state's
// shown_rev already says which revision a page drew (RFC IE §8 Q6).
const (
	KindEvent = "event"
	KindError = "error"
	// KindPresence is the runtime's notice on input that a member of a
	// shared surface came or went (RFC IH §6.8): never the page's, so
	// CheckMessage refuses it from one.
	KindPresence = "presence"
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
	// TZ is the page's IANA zone beside a date_input's value (RFC HM
	// Amendment 5, D29): the value is the person's wall-clock time with no
	// zone, and the zone says where that clock hangs. It is the page's to
	// say, so it is display context only: the core checks its shape and
	// never reads it as anything else, and it never becomes the value.
	TZ string `json:"tz,omitempty"`
	// SeenRev is the revision of the tree the page drew when the person
	// acted (RFC IH §6.7): the page's claim, held to 0..rev, beside rev, the
	// stored revision the core checked the event against. Information,
	// except under an exclusive entry, which the core holds to it.
	SeenRev *int `json:"seen_rev,omitempty"`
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
	// The refusals name no revision: the stored one counts changes a
	// person of a shared surface may not see (RFC IH §6.4).
	if m.Rev == nil || *m.Rev < 0 || *m.Rev > t.Rev {
		return invalidf("rev must be a revision the surface has had")
	}
	if m.SeenRev != nil && (*m.SeenRev < 0 || *m.SeenRev > *m.Rev) {
		return invalidf("seen_rev must be a revision the surface has had")
	}
	switch m.Kind {
	case KindError:
		if channel != ChannelInput || m.Node != "" || m.Name != "" || len(m.Value) > 0 || m.Label != "" || m.ValueLabel != "" || m.TZ != "" || m.SeenRev != nil {
			return invalidf("error goes on input and carries only rev and message")
		}
		if m.Message == "" || utf8.RuneCountInString(m.Message) > MaxErrorMessage {
			return invalidf("an error's message is 1 to %d characters", MaxErrorMessage)
		}
		return nil
	case KindEvent:
	default:
		return invalidf("kind must be event or error")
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
	var sentBy []string // the gestures that send this event on this channel
	if h, ok := themeSwitchHandler(n, m.Name); ok {
		declared, onOtherChannel = h.Wake == wake, h.Wake != wake
	}
	for _, g := range sortedKeys(n.On) {
		h := n.On[g]
		if h.Event != m.Name {
			continue
		}
		if h.Wake == wake {
			declared = true
			sentBy = append(sentBy, g)
			continue
		}
		onOtherChannel = true
	}
	if !declared {
		if onOtherChannel {
			return invalidf("node %q's event %q goes on the other channel (its wake flag)", n.ID, m.Name)
		}
		return invalidf("node %q declares no event %q", n.ID, m.Name)
	}
	spec, _ := specOf(n.Type)
	if err := checkEventValue(spec, n, sentBy, m.Value); err != nil {
		return err
	}
	if m.TZ != "" {
		if spec.custom || !takesTimeZone(n) {
			return invalidf("node %q: only a date_input's event, or a form's holding one, carries tz", n.ID)
		}
		if !ValidTimeZone(m.TZ) {
			return invalidf("node %q: tz is an IANA zone name of at most %d characters", n.ID, MaxTimeZone)
		}
	}
	// Labels are the core's to set; one that is there must be the tree's.
	if m.Label != "" || m.ValueLabel != "" {
		if label, valueLabel := EventLabels(t, m.Node, m.Value); m.Label != label || m.ValueLabel != valueLabel {
			return invalidf("node %q: the event's labels are not the tree's", n.ID)
		}
	}
	return nil
}

// checkEventValue checks an event's value by the node's type. Where the
// gestures carry different values, one that any gesture sending the event
// could carry is taken: the message names the event, not the gesture.
func checkEventValue(spec typeSpec, n *Node, sentBy []string, v json.RawMessage) error {
	if spec.gestureValue == nil {
		return spec.value(n, v)
	}
	var err error
	for _, g := range sentBy {
		if err = spec.gestureValue(n, g, v); err == nil {
			return nil
		}
	}
	return err
}

// State is what the shell keeps on the state channel.
type State struct {
	Fluid int                        `json:"fluid"`
	Rev   *int                       `json:"rev"`
	Local map[string]json.RawMessage `json:"local,omitempty"`
	Host  *Host                      `json:"host,omitempty"`
}

// Host is the display context the client gave the page (RFC HM §7, P3), as
// the page publishes it for the agent. The client's design tokens stay in
// the page (they style it and tell the agent nothing it needs), so a state
// carrying them is refused as any unknown key is. Every field is a scalar,
// and the zero values travel: reduced_motion false is an answer.
type Host struct {
	ColorScheme   string   `json:"color_scheme,omitempty"`
	Locale        string   `json:"locale,omitempty"`
	Width         *float64 `json:"width,omitempty"`
	Height        *float64 `json:"height,omitempty"`
	ReducedMotion *bool    `json:"reduced_motion,omitempty"`
	Visible       *bool    `json:"visible,omitempty"`
	// Theme is the theme of the surface's design the page draws (RFC HM
	// Amendment 4): what auto chose, which only the page knows (it reads
	// prefers-contrast). "" while the surface has no design.
	Theme string `json:"theme,omitempty"`
	// BlendRejected names the colour pairs of the client's tokens the page
	// would not draw under blend_host, because they fell below the contrast
	// floor (§A4.6): it drew the design's own colours for them.
	BlendRejected []string `json:"blend_rejected,omitempty"`
}

// BlendPairs are the colour pairs a blend may be rejected for, as the page
// names them.
var BlendPairs = []string{"fg/bg", "fg/surface", "muted/bg", "accent/bg", "accent_fg/accent"}

// Bounds of the host context. The page holds a client's context to the
// same rules before it publishes it (shell.js, hostContext).
const (
	MaxHostLocale = 35
	MaxHostSize   = 100000
)

// hostLocale is a conservative reading of BCP 47: a language and up to four
// subtags. The locale reaches the agent's context, so nothing that is not a
// tag gets through it.
var hostLocale = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{1,8}){0,4}$`)

// ValidLocale reports whether s is a locale the host context may carry: a
// BCP 47 tag of at most MaxHostLocale characters.
func ValidLocale(s string) bool {
	return s != "" && len(s) <= MaxHostLocale && hostLocale.MatchString(s)
}

// checkHost holds the host context to values a client can mean.
func checkHost(h *Host) error {
	switch h.ColorScheme {
	case "", "light", "dark":
	default:
		return invalidf("host color_scheme is light or dark")
	}
	if h.Locale != "" && (len(h.Locale) > MaxHostLocale || !hostLocale.MatchString(h.Locale)) {
		return invalidf("host locale is a BCP 47 tag of at most %d characters", MaxHostLocale)
	}
	for _, v := range []*float64{h.Width, h.Height} {
		if v != nil && (*v < 0 || *v > MaxHostSize) {
			return invalidf("host sizes are between 0 and %d", MaxHostSize)
		}
	}
	if h.Theme != "" && !themeName.MatchString(h.Theme) {
		return invalidf("host theme is a theme name: a lower-case letter, then letters, digits and -, at most 32")
	}
	if len(h.BlendRejected) > len(BlendPairs) {
		return invalidf("host blend_rejected names at most %d pairs", len(BlendPairs))
	}
	for _, p := range h.BlendRejected {
		if !contains(BlendPairs, p) {
			return invalidf("host blend_rejected names a pair of %s", strings.Join(BlendPairs, ", "))
		}
	}
	return nil
}

// MergeState is the state to keep when the page posts next over the stored
// state prev (the state channel's last message, nil for none). A half the
// post leaves out is kept from prev: a host-only post (the client's
// context changed, no gesture) keeps the person's bound input, and a
// local-only one keeps the host context. Several views of one surface each
// post their own halves, so neither wipes what the other said. Of prev's
// local, only the keys the tree t still binds, holding a value their input
// could send, are kept, so a screen the agent replaced never blocks a later
// post. An unreadable prev is ignored. The result is checked by
// CheckMessage as any state is.
func MergeState(t Tree, prev []byte, next State) State {
	if prev == nil || (next.Local != nil && next.Host != nil) {
		return next
	}
	var old State
	if json.Unmarshal(prev, &old) != nil {
		return next
	}
	if next.Host == nil {
		next.Host = old.Host
	}
	if next.Local == nil && len(old.Local) > 0 && t.Root != nil {
		inputs := map[string]*Node{}
		walk(t.Root, nil, func(n, _ *Node) bool {
			if n.Bind != "" {
				inputs[n.Bind] = n
			}
			return true
		})
		kept := map[string]json.RawMessage{}
		for k, v := range old.Local {
			if in, ok := inputs[k]; ok && catalog[in.Type].value != nil && catalog[in.Type].value(in, v) == nil {
				kept[k] = v
			}
		}
		if len(kept) > 0 {
			next.Local = kept
		}
	}
	return next
}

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
		return invalidf("rev must be a revision the surface has had")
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
	if s.Host != nil {
		return checkHost(s.Host)
	}
	return nil
}

// ErrNoNode is an event of a node the tree does not have: the page that sent
// it shows an older tree.
var ErrNoNode = errors.New("fluid: no such node")

// ErrNoRow is an event of a list's item or a table's row, named by a
// well-formed key, that the core no longer holds for the node: the page drew
// rows the data has since dropped (RFC HM D38). Like ErrNoNode it is the
// page being behind, not the person's mistake.
var ErrNoRow = errors.New("fluid: no such row")

// IsStale reports whether err refuses an event only because the page shows
// an older tree or older rows than the core holds (ErrNoNode, ErrNoRow): the
// intake answers it 409 stale and the page drops the event quietly.
func IsStale(err error) bool {
	return errors.Is(err, ErrNoNode) || errors.Is(err, ErrNoRow)
}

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
	h, ok := handlerFor(n, name)
	if !ok {
		return "", invalidf("node %q declares no event %q", node, name)
	}
	if h.Wake {
		return ChannelEvents, nil
	}
	return ChannelInput, nil
}

// EventMessage builds the message of an event of node, as the core's
// intake publishes it: placed on events or input by the node's wake,
// checked against the tree (CheckMessage), and labelled from the tree
// (EventLabels). A snapshot's actions (RFC IE §4.9) are checked by it too,
// so what they return is what the intake would have published. tz is the
// page's zone, sent beside a date_input's value ("" for none).
func EventMessage(t Tree, node, name string, value json.RawMessage, tz string) (string, []byte, error) {
	return EventMessageSeen(t, node, name, value, tz, nil)
}

// EventMessageSeen is EventMessage with the revision the page drew when the
// person acted (RFC IH §6.7), nil when the page sent none.
func EventMessageSeen(t Tree, node, name string, value json.RawMessage, tz string, seenRev *int) (string, []byte, error) {
	channel, err := EventChannel(t, node, name)
	if err != nil {
		return "", nil, err
	}
	rev := t.Rev
	if seenRev != nil && *seenRev > rev {
		// A page cannot have drawn a revision past the stored one: taken as
		// the stored one, never refused, so the answer is no probe of how
		// far the stored tree has moved (RFC IH §6.4).
		seenRev = &rev
	}
	m := Message{Fluid: Version, Kind: KindEvent, Rev: &rev, Node: node, Name: name, Value: value, TZ: tz, SeenRev: seenRev}
	body, err := json.Marshal(m)
	if err != nil {
		return "", nil, err
	}
	// The labels are looked up only for a value the check has passed, so
	// an oversized value is refused before any work is done on it.
	if err := CheckMessage(t, channel, body); err != nil {
		return "", nil, err
	}
	m.Label, m.ValueLabel = EventLabels(t, node, value)
	if m.Label == "" && m.ValueLabel == "" {
		return channel, body, nil
	}
	if body, err = json.Marshal(m); err != nil {
		return "", nil, err
	}
	return channel, body, nil
}
