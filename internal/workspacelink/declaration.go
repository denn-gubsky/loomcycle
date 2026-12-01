package workspacelink

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// The bounds of one declared channel (RFC HL §2). A bound the declaration
// leaves unset is written in at its default, so the stored value says what
// is enforced.
const (
	// DefaultMaxMessages is how many messages a channel keeps, dropping the
	// oldest; MaxMaxMessages the most a declaration may ask for.
	DefaultMaxMessages = 256
	MaxMaxMessages     = 10000
	// DefaultTTLSeconds is how long a message lives; MaxTTLSeconds (30
	// days) the most a declaration may ask for.
	DefaultTTLSeconds = 86400
	MaxTTLSeconds     = 30 * 86400
	// DefaultMaxPerMinute is how many publishes the application may make
	// on a channel a minute; MaxMaxPerMinute the most a declaration may ask
	// for.
	DefaultMaxPerMinute = 60
	MaxMaxPerMinute     = 6000
	// MaxMessageBytes is one message's size bound, the default and the
	// most: the channel limit every surface puts on a message
	// (builtin.ChannelMaxValueBytes; a test keeps them equal).
	MaxMessageBytes = 64 << 10
)

// The bounds of a channel's schema. Small on purpose: the schema is a
// contract an application can read and a reviewer can check, not a
// validator for arbitrary documents.
const (
	// MaxSchemaDepth is how deep properties may nest: the schema itself is
	// depth 1, a property's schema depth 2.
	MaxSchemaDepth = 4
	// MaxSchemaBytes bounds one channel's schema as written.
	MaxSchemaBytes = 8 << 10
	// MaxEnumValues bounds one enum's values.
	MaxEnumValues = 64
)

// declaredChannel is one channel as written. Pointers tell an unset bound
// (the default) from a bound written as zero (refused).
type declaredChannel struct {
	From         string          `json:"from"`
	Wake         *bool           `json:"wake"`
	Listen       *bool           `json:"listen"`
	MaxMessages  *int            `json:"max_messages"`
	TTLSeconds   *int            `json:"ttl_s"`
	MaxPerMinute *int            `json:"max_per_minute"`
	MaxBytes     *int            `json:"max_bytes"`
	Schema       json.RawMessage `json:"schema"`
}

// ParseDeclaration reads a workspace's channel declaration, the JSON object
// `open` and `op=channels` take (RFC HL §2): channel name to
// {from, wake?, listen?, max_messages?, ttl_s?, max_per_minute?, max_bytes?,
// schema?}. maxChannels is workspace.link.max_channels, resolved.
//
// It refuses an unknown key, a name wsspec does not accept (the runtime's
// own _runtime included), a direction other than app or agent, wake or
// listen on a channel the agent publishes on, wake with listen false, a
// bound out of range, a schema outside the subset, and more than
// maxChannels channels (_runtime, never declared, is not counted). Every
// unset bound is written in at its default. An absent or null declaration,
// and one of no channels, is nil: none declared.
func ParseDeclaration(raw json.RawMessage, maxChannels int) (store.WorkspaceChannels, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var byName map[string]json.RawMessage
	if err := json.Unmarshal(raw, &byName); err != nil {
		return nil, fmt.Errorf("channels: want an object of channel name to declaration: %w", err)
	}
	// _runtime is not counted: it is refused below with its own reason.
	counted := len(byName)
	if _, ok := byName[wsspec.RuntimeChannel]; ok {
		counted--
	}
	if counted > maxChannels {
		return nil, fmt.Errorf("channels: %d declared, at most %d (workspace.link.max_channels)", counted, maxChannels)
	}
	if len(byName) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	// Sorted, so the first refusal named is the same on every call.
	sort.Strings(names)
	out := make(store.WorkspaceChannels, len(byName))
	for _, name := range names {
		ch, err := parseChannel(name, byName[name])
		if err != nil {
			return nil, err
		}
		out[name] = ch
	}
	return out, nil
}

func parseChannel(name string, raw json.RawMessage) (store.WorkspaceChannel, error) {
	if name == wsspec.RuntimeChannel {
		return store.WorkspaceChannel{}, fmt.Errorf("channels.%s: the runtime's own channel, which every workspace with channels has; it is not declared", name)
	}
	if !wsspec.ValidChannelName(name) {
		return store.WorkspaceChannel{}, fmt.Errorf("channels.%s: not a channel name (1 to %d of a-z, 0-9, _ and -, starting with a letter or a digit)", name, wsspec.MaxChannelNameLen)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var d declaredChannel
	if err := dec.Decode(&d); err != nil {
		return store.WorkspaceChannel{}, fmt.Errorf("channels.%s: %w", name, err)
	}
	if dec.More() {
		return store.WorkspaceChannel{}, fmt.Errorf("channels.%s: more than one value", name)
	}
	ch := store.WorkspaceChannel{From: d.From}
	switch d.From {
	case store.WorkspaceChannelFromApp:
		if d.Wake != nil {
			ch.Wake = *d.Wake
		}
		// listen: true is the default; one spelling is stored for it.
		if d.Listen != nil && !*d.Listen {
			if ch.Wake {
				return store.WorkspaceChannel{}, fmt.Errorf("channels.%s: wake needs the run to listen; drop listen: false or wake", name)
			}
			ch.Listen = d.Listen
		}
	case store.WorkspaceChannelFromAgent:
		// The agent publishes and the application reads: nothing arrives
		// in the run, so there is nothing to listen to or be woken by.
		if d.Wake != nil || d.Listen != nil {
			return store.WorkspaceChannel{}, fmt.Errorf("channels.%s: wake and listen are only for a from: app channel", name)
		}
	default:
		return store.WorkspaceChannel{}, fmt.Errorf("channels.%s: from %q is not app or agent", name, d.From)
	}
	var err error
	if ch.MaxMessages, err = bound(name, "max_messages", d.MaxMessages, DefaultMaxMessages, MaxMaxMessages); err != nil {
		return store.WorkspaceChannel{}, err
	}
	if ch.TTLSeconds, err = bound(name, "ttl_s", d.TTLSeconds, DefaultTTLSeconds, MaxTTLSeconds); err != nil {
		return store.WorkspaceChannel{}, err
	}
	if ch.MaxPerMinute, err = bound(name, "max_per_minute", d.MaxPerMinute, DefaultMaxPerMinute, MaxMaxPerMinute); err != nil {
		return store.WorkspaceChannel{}, err
	}
	if ch.MaxBytes, err = bound(name, "max_bytes", d.MaxBytes, MaxMessageBytes, MaxMessageBytes); err != nil {
		return store.WorkspaceChannel{}, err
	}
	if s := bytes.TrimSpace(d.Schema); len(s) > 0 && !bytes.Equal(s, []byte("null")) {
		if len(s) > MaxSchemaBytes {
			return store.WorkspaceChannel{}, fmt.Errorf("channels.%s.schema: %d bytes, at most %d", name, len(s), MaxSchemaBytes)
		}
		if _, err := compileSchema(s, 1); err != nil {
			return store.WorkspaceChannel{}, fmt.Errorf("channels.%s.schema: %w", name, err)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, s); err != nil {
			return store.WorkspaceChannel{}, fmt.Errorf("channels.%s.schema: %w", name, err)
		}
		ch.Schema = json.RawMessage(compact.Bytes())
	}
	return ch, nil
}

// bound is a declared bound: def when unset, else the value when it is from
// 1 to most.
func bound(channel, key string, v *int, def, most int) (int, error) {
	if v == nil {
		return def, nil
	}
	if *v < 1 || *v > most {
		return 0, fmt.Errorf("channels.%s.%s: %d is out of range (1 to %d)", channel, key, *v, most)
	}
	return *v, nil
}

// ErrTooLarge is a message over its channel's max_bytes (the link answers
// 413).
var ErrTooLarge = errors.New("message is over the channel's max_bytes")

// ErrInvalidMessage is a message that is not JSON or does not match its
// channel's schema (the link answers 422).
var ErrInvalidMessage = errors.New("message does not match the channel's declaration")

// ValidateMessage checks one message against the channel it is published
// on: within max_bytes, valid JSON, and matching the schema when the channel
// has one. A channel whose stored bound is unset is held to MaxMessageBytes,
// never to nothing. Its errors wrap ErrTooLarge or ErrInvalidMessage.
func ValidateMessage(ch store.WorkspaceChannel, body []byte) error {
	limit := ch.MaxBytes
	if limit <= 0 || limit > MaxMessageBytes {
		limit = MaxMessageBytes
	}
	if len(body) > limit {
		return fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, len(body), limit)
	}
	if !json.Valid(body) {
		return fmt.Errorf("%w: not JSON", ErrInvalidMessage)
	}
	if len(bytes.TrimSpace(ch.Schema)) == 0 {
		return nil
	}
	// A stored schema that no longer compiles fails closed: the message is
	// refused, never let past a contract that cannot be read.
	sch, err := compileSchema(ch.Schema, 1)
	if err != nil {
		return fmt.Errorf("%w: the channel's schema cannot be read: %v", ErrInvalidMessage, err)
	}
	v, err := decodeValue(body)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidMessage, err)
	}
	if err := sch.match(v, "$"); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidMessage, err)
	}
	return nil
}
