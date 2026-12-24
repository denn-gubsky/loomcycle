// Package modelconfig is the model configuration that changes while the
// service runs (RFC IU): the layers an admin or a tenant operator stores over
// the operator's YAML, and the one effective configuration a tenant's runs
// resolve against.
//
//	YAML (config.Config)  →  deployment layer  →  tenant layer  =  Effective
//
// Each layer states only what it changes. Build is pure: it reads no store and
// calls no provider, so what a change does can be computed before it is saved
// (a dry run) with the code the runs use. Manager keeps one replica's layers in
// step with the store.
package modelconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// Limits of one layer (RFC IU §6).
const (
	MaxLayerBytes = 256 << 10
	MaxAliases    = 200
	maxUserTiers  = 50
	maxCandidates = 20
	maxPrices     = 1000
	maxNameLen    = 128
)

// Layer is one stored document: what this layer changes, and nothing else.
//
// Removing an inherited entry is said in Hide, not with a null entry: a change
// arrives as a JSON merge patch, where null already means "take this out of
// the layer" (the entry goes back to what it inherits), so a null could not
// also be stored to mean "hide it".
type Layer struct {
	// Providers are endpoints of the tenant's own, by the id the other blocks
	// name them by. A tenant's layer only.
	Providers map[string]OwnProvider `json:"providers,omitempty"`
	Models    map[string]Alias       `json:"models,omitempty"`
	// Tiers replaces a tier's candidate list whole.
	Tiers map[string][]Candidate `json:"tiers,omitempty"`
	// UserTiers merges field by field, and by tier name inside Tiers.
	UserTiers map[string]UserTier `json:"user_tiers,omitempty"`
	// ProviderPriority replaces the inherited order whole. A layer that sets it
	// also gives up list order for the tier lists it holds or inherits; see
	// Effective.ListOrder.
	ProviderPriority []string  `json:"provider_priority,omitempty"`
	Defaults         *Defaults `json:"defaults,omitempty"`
	Pricing          *Pricing  `json:"pricing,omitempty"`
	Hide             *Hide     `json:"hide,omitempty"`
}

// Alias is one model alias: config.ModelRef in the API's spelling.
type Alias struct {
	Provider     string `json:"provider"`
	Model        string `json:"model,omitempty"`
	ModelPattern string `json:"model_pattern,omitempty"`
	Kind         string `json:"kind,omitempty"`
}

// Candidate is one entry of a tier: an alias, written as a plain string, or a
// provider and a model.
type Candidate struct {
	Provider string
	Model    string
}

type candidateObject struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// UnmarshalJSON implements json.Unmarshaler.
func (c *Candidate) UnmarshalJSON(b []byte) error {
	if b = bytes.TrimSpace(b); len(b) > 0 && b[0] == '"' {
		*c = Candidate{}
		return json.Unmarshal(b, &c.Model)
	}
	var o candidateObject
	if err := strictDecode(b, &o); err != nil {
		return err
	}
	*c = Candidate(o)
	return nil
}

// MarshalJSON implements json.Marshaler.
func (c Candidate) MarshalJSON() ([]byte, error) {
	if c.Provider == "" {
		return json.Marshal(c.Model)
	}
	return json.Marshal(candidateObject(c))
}

func (c Candidate) String() string {
	if c.Provider == "" {
		return c.Model
	}
	return c.Provider + "/" + c.Model
}

// UserTier changes the fields it sets of a user tier, or declares a new one.
type UserTier struct {
	ProviderPriority    []string               `json:"provider_priority,omitempty"`
	Tiers               map[string][]Candidate `json:"tiers,omitempty"`
	FallbackOnError     *bool                  `json:"fallback_on_error,omitempty"`
	MaxFallbackAttempts *int                   `json:"max_fallback_attempts,omitempty"`
	RetryAttempts       *int                   `json:"retry_attempts,omitempty"`
	RateLimitCooldownMs *int                   `json:"rate_limit_cooldown_ms,omitempty"`
}

// Defaults is the model of an agent that names none. Model may be an alias.
type Defaults struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

// Pricing prices models by "provider/model" (config.PricingConfig).
type Pricing struct {
	Currency string           `json:"currency,omitempty"`
	Models   map[string]Price `json:"models,omitempty"`
}

// Price is config.ModelPrice in the API's spelling.
type Price struct {
	Input           float64 `json:"input,omitempty"`
	Output          float64 `json:"output,omitempty"`
	CacheWrite      float64 `json:"cache_write,omitempty"`
	CacheWriteLong  float64 `json:"cache_write_long,omitempty"`
	CacheRead       float64 `json:"cache_read,omitempty"`
	PerMinute       float64 `json:"per_minute,omitempty"`
	PerMillionChars float64 `json:"per_million_chars,omitempty"`
	PerPiece        float64 `json:"per_piece,omitempty"`
	ImageInput      float64 `json:"image_input,omitempty"`
	ImageOutput     float64 `json:"image_output,omitempty"`
	Currency        string  `json:"currency,omitempty"`
}

// Hide names inherited entries this layer takes away.
type Hide struct {
	Models    []string `json:"models,omitempty"`
	Tiers     []string `json:"tiers,omitempty"`
	UserTiers []string `json:"user_tiers,omitempty"`
}

// ErrInvalidLayer marks a document that is not a layer at all: not JSON, an
// unknown field, or over a size limit.
var ErrInvalidLayer = errors.New("invalid model configuration")

// Decode reads a stored or proposed layer. Unknown fields are refused: a
// misspelt block would otherwise be saved and change nothing.
func Decode(body []byte) (*Layer, error) {
	if len(body) > MaxLayerBytes {
		return nil, fmt.Errorf("%w: %d bytes, and the limit is %d", ErrInvalidLayer, len(body), MaxLayerBytes)
	}
	l := &Layer{}
	if err := strictDecode(body, l); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidLayer, err)
	}
	// An empty order would be dropped on the way to the store, so its writer
	// would believe it was saved.
	if l.ProviderPriority != nil && len(l.ProviderPriority) == 0 {
		return nil, fmt.Errorf("%w: provider_priority is empty: name a provider, or leave it out", ErrInvalidLayer)
	}
	for name, ut := range l.UserTiers {
		if ut.ProviderPriority != nil && len(ut.ProviderPriority) == 0 {
			return nil, fmt.Errorf("%w: user_tiers.%s.provider_priority is empty: name a provider, or leave it out", ErrInvalidLayer, name)
		}
	}
	// A block left with nothing in it is no block (Empty).
	if h := l.Hide; h != nil && len(h.Models)+len(h.Tiers)+len(h.UserTiers) == 0 {
		l.Hide = nil
	}
	if l.Defaults != nil && *l.Defaults == (Defaults{}) {
		l.Defaults = nil
	}
	if l.Pricing != nil && l.Pricing.Currency == "" && len(l.Pricing.Models) == 0 {
		l.Pricing = nil
	}
	return l, nil
}

func strictDecode(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected data after the document")
	}
	var doc any
	if err := json.Unmarshal(b, &doc); err != nil {
		return err
	}
	return exactKeys(doc, reflect.TypeOf(v), "")
}

// exactKeys refuses a field name that differs from t's in case.
// encoding/json accepts one, so "Tiers" beside a stored "tiers" would pass as
// a known field and then lose to it. Values are not checked, and a null is
// fine: in a merge patch it takes the field out.
func exactKeys(doc any, t reflect.Type, at string) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == reflect.TypeFor[Candidate]() {
		t = reflect.TypeFor[candidateObject]()
	}
	switch d := doc.(type) {
	case []any:
		if t.Kind() != reflect.Slice {
			return nil // the wrong type, which the decoder reports
		}
		for _, v := range d {
			if err := exactKeys(v, t.Elem(), at); err != nil {
				return err
			}
		}
	case map[string]any:
		for k, v := range d {
			switch t.Kind() {
			case reflect.Map:
				if err := exactKeys(v, t.Elem(), at+k+"."); err != nil {
					return err
				}
			case reflect.Struct:
				ft := fieldType(t, k)
				if ft == nil {
					return fmt.Errorf("unknown field %q", at+k)
				}
				if err := exactKeys(v, ft, at+k+"."); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func fieldType(t reflect.Type, key string) reflect.Type {
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name == key {
			return t.Field(i).Type
		}
	}
	return nil
}

// Empty reports whether the layer changes nothing.
func (l *Layer) Empty() bool {
	if l == nil {
		return true
	}
	b, err := json.Marshal(l)
	return err == nil && string(b) == "{}"
}

// Patch applies a JSON merge patch (RFC 7396) to the layer document current
// ("" or nil for none) and returns the new document, decoded and in canonical
// form. A null takes an entry out of the layer.
func Patch(current, patch []byte) (*Layer, []byte, error) {
	if len(patch) > MaxLayerBytes {
		return nil, nil, fmt.Errorf("%w: the patch is %d bytes, and the limit is %d", ErrInvalidLayer, len(patch), MaxLayerBytes)
	}
	doc := map[string]any{}
	if len(bytes.TrimSpace(current)) > 0 {
		if err := decodeNumbers(current, &doc); err != nil {
			return nil, nil, fmt.Errorf("%w: the stored document: %v", ErrInvalidLayer, err)
		}
	}
	var p map[string]any
	if err := decodeNumbers(patch, &p); err != nil {
		return nil, nil, fmt.Errorf("%w: the patch: %v", ErrInvalidLayer, err)
	}
	if p == nil {
		return nil, nil, fmt.Errorf("%w: the patch must be a JSON object", ErrInvalidLayer)
	}
	// Before the merge: a misspelt field set to null would leave no trace.
	if err := exactKeys(p, reflect.TypeFor[Layer](), ""); err != nil {
		return nil, nil, fmt.Errorf("%w: the patch: %v", ErrInvalidLayer, err)
	}
	merged, err := json.Marshal(mergePatch(doc, p))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidLayer, err)
	}
	l, err := Decode(merged)
	if err != nil {
		return nil, nil, err
	}
	body, err := json.Marshal(l)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidLayer, err)
	}
	// Writing numbers out in full can make the document longer than it arrived.
	if len(body) > MaxLayerBytes {
		return nil, nil, fmt.Errorf("%w: the document would be %d bytes, and the limit is %d", ErrInvalidLayer, len(body), MaxLayerBytes)
	}
	return l, body, nil
}

// decodeNumbers keeps numbers as they were written, so a patch does not round
// a stored price.
func decodeNumbers(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected data after the document")
	}
	return nil
}

func mergePatch(doc, patch map[string]any) map[string]any {
	if doc == nil {
		doc = map[string]any{}
	}
	for k, v := range patch {
		switch pv := v.(type) {
		case nil:
			delete(doc, k)
		case map[string]any:
			cur, _ := doc[k].(map[string]any)
			doc[k] = mergePatch(cur, pv)
		default:
			doc[k] = v
		}
	}
	return doc
}

// ref is the alias as it stands in front of was, the one of its name so far.
func (a Alias) ref(was config.ModelRef, had bool) config.ModelRef {
	r := config.ModelRef{Provider: a.Provider, Model: a.Model, ModelPattern: a.ModelPattern, Kind: a.Kind, Stored: true}
	if had {
		if op, ok := was.BesideProvider(); ok {
			r.Was = &op
		}
	}
	return r
}

func candidates(in []Candidate) []config.TierCandidate {
	out := make([]config.TierCandidate, len(in))
	for i, c := range in {
		out[i] = config.TierCandidate{Provider: c.Provider, Model: c.Model}
	}
	return out
}
