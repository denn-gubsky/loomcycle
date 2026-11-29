package search

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

// RFC HK P3: provider_options. What has no common meaning across providers is
// passed per provider, and each driver decodes its entry into its own typed
// struct: an unknown key, a wrong type or an out-of-range value refuses the
// whole call before any request is sent. Drivers build their requests from
// these typed fields only, so no caller text reaches a provider as a raw
// parameter, header or URL.

// ValidateProviderOptions checks raw, the provider_options entry for provider
// id, against that driver's allowlist. It needs no constructed driver, so
// options for a provider outside the call's cascade are checked too: a typo
// should not wait for a fallover to surface.
func ValidateProviderOptions(id string, raw json.RawMessage) error {
	var err error
	switch id {
	case "brave":
		_, err = decodeBraveOptions(raw)
	case "searxng":
		_, err = decodeSearXNGOptions(raw)
	case "serper":
		_, err = decodeSerperOptions(raw)
	case "exa":
		_, err = decodeExaOptions(raw)
	case "tavily":
		_, err = decodeTavilyOptions(raw)
	default:
		return fmt.Errorf("%q is not a search provider (want one of %v)", id, KnownProviderIDs())
	}
	return err
}

// decodeOptions decodes raw strictly into v: an unknown key, a type mismatch
// or trailing data is an error. Empty or null raw leaves v at its zero value.
func decodeOptions(raw json.RawMessage, v any) error {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s", strings.TrimPrefix(err.Error(), "json: "))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("trailing data after the options object")
	}
	return nil
}

// oneOf checks that v, when set, is one of allowed.
func oneOf(field, v string, allowed ...string) error {
	if v == "" {
		return nil
	}
	for _, a := range allowed {
		if v == a {
			return nil
		}
	}
	return fmt.Errorf("%s must be one of %s, not %q", field, strings.Join(allowed, ", "), v)
}

// intRange checks that *v, when set, is within [lo, hi].
func intRange(field string, v *int, lo, hi int) error {
	if v != nil && (*v < lo || *v > hi) {
		return fmt.Errorf("%s must be between %d and %d, not %d", field, lo, hi, *v)
	}
	return nil
}

// plainText checks a free-text option: bounded, valid UTF-8, no control
// characters (a newline included), so it cannot split a request.
func plainText(field, v string, max int) error {
	if len(v) > max {
		return fmt.Errorf("%s takes at most %d bytes", field, max)
	}
	if !utf8.ValidString(v) {
		return fmt.Errorf("%s is not valid UTF-8", field)
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s contains a control character", field)
		}
	}
	return nil
}

// optionName is a name-like option value (a SearXNG engine).
var optionName = regexp.MustCompile(`^[a-z0-9 _.-]{1,64}$`)
