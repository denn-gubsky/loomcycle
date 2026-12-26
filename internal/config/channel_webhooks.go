package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ChannelWebhook binds a channel to an outbound webhook (RFC HX §5A): every
// message published to the channel is queued for delivery to the webhook
// through the outbox, with no agent in between. The request body is an
// envelope around the message (channel, message_id, published_at, payload);
// Params fill the parameters the webhook declares, and are literals written
// with the binding — a message never supplies one.
//
// A binding is written with the channel definition: the operator's yaml, or a
// runtime channel's create/update outside a run. A run never writes one: it
// would let a model route the channel's messages to an endpoint that carries
// a stored credential.
type ChannelWebhook struct {
	// Name is the outbound webhook's name, resolved at the level of the
	// stream a message is on (a tenant's, for a tenant-scope channel).
	Name string `yaml:"name" json:"name"`
	// Params are the literal values of the webhook's parameters: strings,
	// numbers or booleans.
	Params map[string]any `yaml:"params,omitempty" json:"params,omitempty"`
}

// MaxChannelWebhooks is the most webhooks one channel may deliver to.
const MaxChannelWebhooks = 8

// UnmarshalJSON decodes a binding strictly, keeping numbers exact (a
// map[string]any would round a large integer through float64) and refusing
// an unknown key, so "parms" is an error rather than a binding with none.
func (b *ChannelWebhook) UnmarshalJSON(data []byte) error {
	type plain ChannelWebhook
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var p plain
	if err := dec.Decode(&p); err != nil {
		return err
	}
	*b = ChannelWebhook(p)
	return nil
}

// channelWebhooksScopes are the channel scopes a binding is accepted on: a
// tenant's own stream (tenant), the operator's (global, whose operator layer
// is delivered), and each user's own stream (user, delivered to that user's
// webhook of the name, else the tenant's — RFC HX P4b). An agent-scope
// channel has a stream per agent and no user to resolve a webhook for; it
// stays refused.
var channelWebhooksScopes = map[string]bool{"tenant": true, "global": true, "user": true}

// ValidateChannelWebhooks checks a channel's webhooks where the channel is
// declared — the operator's yaml at load (static true), a runtime channel on
// create, update or restore (static false): the shape, the scope, and that
// the channel may carry them. It does not look the webhooks up: definitions
// are runtime data, which a runtime write checks with
// CheckChannelWebhookDef and the forwarder checks again on every message.
func ValidateChannelWebhooks(channel, scope string, ws []ChannelWebhook, static bool) error {
	if len(ws) == 0 {
		return nil
	}
	if len(ws) > MaxChannelWebhooks {
		return fmt.Errorf("webhooks: %d entries, at most %d", len(ws), MaxChannelWebhooks)
	}
	if strings.HasPrefix(channel, "_system/") && !static {
		return errors.New("webhooks: a _system/ channel is bound to a webhook only in the operator's config")
	}
	if strings.HasPrefix(channel, "documents/") {
		return errors.New("webhooks: a documents/ channel cannot deliver to a webhook")
	}
	if !channelWebhooksScopes[scope] {
		return fmt.Errorf("webhooks: a %s-scope channel cannot deliver to a webhook; only a tenant-, user- or global-scope channel can (a %s-scope channel has a stream per %s and no user to deliver for)", scope, scope, scope)
	}
	seen := make(map[string]bool, len(ws))
	for i, w := range ws {
		if !ValidOutboundWebhookName(w.Name) {
			return fmt.Errorf("webhooks[%d]: %q is not a webhook name (lowercase letters, digits and '-', starting with a letter, at most 63)", i, w.Name)
		}
		if seen[w.Name] {
			return fmt.Errorf("webhooks[%d]: %q is listed twice", i, w.Name)
		}
		seen[w.Name] = true
		if len(w.Params) > maxOutboundParams {
			return fmt.Errorf("webhooks[%d].params: at most %d (got %d)", i, maxOutboundParams, len(w.Params))
		}
		for _, k := range sortedParamNames(w.Params) {
			if !outboundParamNameRe.MatchString(k) {
				return fmt.Errorf("webhooks[%d].params: %q is not a parameter name", i, k)
			}
			if !literalParam(w.Params[k]) {
				return fmt.Errorf("webhooks[%d].params.%s: must be a string, a number or a boolean", i, k)
			}
		}
	}
	return nil
}

// CheckChannelWebhookDef checks a binding against the definition its name
// resolves to: the webhook allows queued sends, sends a body (the envelope),
// and the binding's params fill every parameter it requires and none it does
// not declare, each with a value the declaration accepts.
func CheckChannelWebhookDef(b ChannelWebhook, def OutboundWebhook) error {
	r := def.Resolved()
	if !r.Allows(OutboundModeSend) {
		return fmt.Errorf("webhook %q does not allow send (its modes: %v); a channel queues its messages", b.Name, r.Modes)
	}
	if !r.TakesBody() {
		return fmt.Errorf("webhook %q is %s, which sends no body; a channel sends each message as the body", b.Name, r.Method)
	}
	values, err := b.ParamsJSON()
	if err != nil {
		return err
	}
	if _, _, err := r.BuildURL(values); err != nil {
		return fmt.Errorf("webhook %q: %w", b.Name, err)
	}
	return nil
}

// ParamsJSON is the binding's params as the JSON values the webhook's URL is
// built from.
func (b ChannelWebhook) ParamsJSON() (map[string]json.RawMessage, error) {
	if len(b.Params) == 0 {
		return nil, nil
	}
	out := make(map[string]json.RawMessage, len(b.Params))
	for k, v := range b.Params {
		if !literalParam(v) {
			return nil, fmt.Errorf("params.%s: must be a string, a number or a boolean", k)
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("params.%s: %w", k, err)
		}
		out[k] = raw
	}
	return out, nil
}

// literalParam reports whether v is a value a binding may give a parameter:
// what yaml and a JSON decode with UseNumber produce for a scalar.
func literalParam(v any) bool {
	switch v.(type) {
	case string, bool, json.Number,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64:
		return true
	}
	return false
}

func sortedParamNames(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
