package openai

import "github.com/denn-gubsky/loomcycle/internal/providers"

// init registers the openai driver with the RFC BF driver registry. Registration
// only records the factory — it constructs nothing and enables nothing (the
// operator's `providers:` config + resolver decide activation). The single
// canonical dialect is "openai-chat" (Chat Completions wire shape); any
// OpenAI-compatible endpoint reuses it via a base_url override.
func init() {
	providers.RegisterDriver("openai", []string{"openai-chat"}, newFromOptions)
}

// newFromOptions builds an openai Driver from the registry DriverOptions — the
// config-driven construction the resolver uses (the RFC BF replacement for the
// pre-registry hardcoded openai.New(...)). A config-declared api_key_env
// re-points tenant/user credential resolution via SetKeyEnvName, so a self-hosted
// OpenAI-compatible mirror can name its own key var. With none, the provider keys
// by OPENAI_API_KEY only at OpenAI's own API; a self-hosted endpoint gets no key
// name, so no tenant's OpenAI key is sent to it (KeyEnvNameFor).
func newFromOptions(o providers.DriverOptions) (providers.Provider, error) {
	d := New(o.APIKey, o.BaseURL, o.StreamOpts, o.HTTPClient)
	if o.ID != "" {
		d.id = o.ID
	}
	d.SetKeyEnvName(o.KeyEnvNameFor(d.KeyEnvName(), defaultBaseURL))
	d.capsPatch = o.Capabilities
	d.SetKeySource(o.KeySource)
	d.auth = o.RequestAuth
	// The openai driver has no driver-specific options today; surface any that
	// were configured as an advisory warning rather than silently dropping them.
	providers.WarnUnknownOptions(o.Logger, "openai", o.Options)
	return d, nil
}
