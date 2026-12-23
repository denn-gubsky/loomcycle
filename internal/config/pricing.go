package config

// pricing.go — RFC AV: the operator-owned price table + per-call cost math.
//
// loomcycle owns pricing (RFC AV decision O1): it already resolves
// (provider, model) per run, so the prices live next to the data. Cost is
// materialized at write time from the table current at that moment — a later
// price edit never rewrites history. A provider/gateway-reported cost, when
// present, overrides the table (handled by the caller, not here).

// PricingConfig is the `pricing:` config block: a default currency + a map of
// "provider/model" → unit prices. Chat, decision and embedder models are priced
// per 1M tokens (input / output / cache_write / cache_write_long / cache_read); speech-to-text
// models are priced per minute of audio (per_minute), billed by the second;
// text-to-speech models are priced per minute of audio produced (per_minute)
// or per 1M characters of input (per_million_chars). One model may carry
// several units; each ledger row is costed by the unit it measures (Cost for
// token rows, CostSeconds for audio seconds, CostChars for input characters).
//
//	pricing:
//	  currency: USD
//	  models:
//	    "anthropic/claude-sonnet-4-6": { input: 3, output: 15, cache_write: 3.75, cache_write_long: 6, cache_read: 0.3 }
//	    "openai/whisper-1":            { per_minute: 0.006 }
//	    "openai/tts-1":                { per_million_chars: 15 }
type PricingConfig struct {
	// Currency is the default ISO currency for every model without its own
	// override (e.g. "USD"). Empty defaults to "USD" at compute time.
	Currency string `yaml:"currency,omitempty"`
	// Models maps a "provider/model" key (the concrete served pair, aliases
	// already resolved) to its unit prices.
	Models map[string]ModelPrice `yaml:"models,omitempty"`
}

// ModelPrice is one model's unit prices: per-1M-token prices, one per token
// bucket (each is billed at a different rate), a per-minute audio price for
// speech models, and a per-1M-character input price for text-to-speech models.
// A per-model Currency overrides the table default.
type ModelPrice struct {
	Input      float64 `yaml:"input"`       // $ per 1M input tokens
	Output     float64 `yaml:"output"`      // $ per 1M output tokens
	CacheWrite float64 `yaml:"cache_write"` // $ per 1M cache-creation tokens (the 5-minute TTL)
	// CacheWriteLong is $ per 1M cache-creation tokens written with the long
	// TTL (Anthropic's 1h, OpenAI's 12h), which costs more than the 5-minute
	// write.
	CacheWriteLong float64 `yaml:"cache_write_long"`
	CacheRead      float64 `yaml:"cache_read"` // $ per 1M cache-read tokens
	PerMinute      float64 `yaml:"per_minute"` // $ per minute of audio (speech-to-text, text-to-speech)
	// PerMillionChars is $ per 1M characters of input text (text-to-speech).
	PerMillionChars float64 `yaml:"per_million_chars"`
	// PerPiece is $ per picture or song an engine makes, for engines billed by
	// the piece. It adds to the token prices; a pair lists the one it is
	// billed by.
	PerPiece float64 `yaml:"per_piece"`
	// ImageInput and ImageOutput are $ per 1M image tokens, for a model that
	// bills them apart from its text tokens. Unset, they are Input and Output.
	ImageInput  float64 `yaml:"image_input"`
	ImageOutput float64 `yaml:"image_output"`
	Currency    string  `yaml:"currency,omitempty"`
}

// Cost returns the money cost of a call's token usage under this table, the
// currency, and whether the (provider, model) pair was priced. Prices are per
// 1M tokens. ok=false ⇒ unpriced (pair absent from the table) → the caller
// records a NULL cost + a pricing_missing signal, never a guess. A found pair
// with all-zero prices (or zero tokens) is a genuine zero cost and returns
// (0, currency, true) — distinct from unpriced.
func (p PricingConfig) Cost(provider, model string, t TokenCounts) (float64, string, bool) {
	mp, currency, ok := p.lookup(provider, model)
	if !ok {
		return 0, "", false
	}
	// A cache price the table leaves out (0) falls back rather than making
	// the bucket free: a read or a write at the input price, a long write at
	// the 5-minute write price. Before RFC IL the cached tokens were also
	// inside the input count, so this keeps an unlisted cache price billing
	// what it billed then, once instead of twice.
	readPrice := orElse(mp.CacheRead, mp.Input)
	writePrice := orElse(mp.CacheWrite, mp.Input)
	longPrice := orElse(mp.CacheWriteLong, writePrice)
	long := min(max(t.CacheWriteLong, 0), t.CacheWrite)
	cost := (float64(t.Input)*mp.Input +
		float64(t.Output)*mp.Output +
		float64(t.CacheWrite-long)*writePrice +
		float64(long)*longPrice +
		float64(t.CacheRead)*readPrice) / 1e6
	return cost, currency, true
}

// orElse is price, or fallback when the table leaves price out (0). A cache
// price cannot be set to a deliberate 0 this way; no provider prices cache
// hits at nothing while charging for input.
func orElse(price, fallback float64) float64 {
	if price == 0 {
		return fallback
	}
	return price
}

// TokenCounts is one call's tokens by bucket, as providers.Usage reports
// them. The buckets are disjoint (RFC IL §3.1): Input is the uncached
// remainder of the prompt, so Input + CacheRead + CacheWrite is the prompt.
// CacheWriteLong is the part of CacheWrite written with the long TTL.
type TokenCounts struct {
	Input, Output              int
	CacheWrite, CacheWriteLong int
	CacheRead                  int
}

// CostSeconds returns the money cost of seconds of audio under this table:
// seconds/60 × per_minute. Currency and the unpriced (ok=false) signal follow
// Cost exactly: an absent pair is unpriced, a listed pair with no per_minute
// is a genuine zero.
func (p PricingConfig) CostSeconds(provider, model string, seconds float64) (float64, string, bool) {
	mp, currency, ok := p.lookup(provider, model)
	if !ok {
		return 0, "", false
	}
	return seconds / 60 * mp.PerMinute, currency, true
}

// CostChars returns the money cost of chars characters of text-to-speech
// input under this table: chars/1e6 × per_million_chars. Currency and the
// unpriced (ok=false) signal follow Cost exactly: an absent pair is unpriced,
// a listed pair with no per_million_chars is a genuine zero.
func (p PricingConfig) CostChars(provider, model string, chars int64) (float64, string, bool) {
	mp, currency, ok := p.lookup(provider, model)
	if !ok {
		return 0, "", false
	}
	return float64(chars) / 1e6 * mp.PerMillionChars, currency, true
}

// CostEmbedding returns the money cost of one embedder call: by its tokens
// when the provider reported them (the input price, per 1M tokens), else by
// its characters when the pair is priced per_million_chars. A listed pair with
// neither — a token price and no reported count — is unpriced (ok=false)
// rather than a zero: the call cost something the table cannot say.
func (p PricingConfig) CostEmbedding(provider, model string, tokens int, tokensReported bool, chars int64) (float64, string, bool) {
	mp, currency, ok := p.lookup(provider, model)
	if !ok {
		return 0, "", false
	}
	switch {
	case tokensReported:
		return float64(tokens) * mp.Input / 1e6, currency, true
	case mp.PerMillionChars > 0:
		return float64(chars) / 1e6 * mp.PerMillionChars, currency, true
	}
	return 0, "", false
}

// GenerationCounts is what one media generation call used. The image tokens are
// apart from the text ones, not inside them.
type GenerationCounts struct {
	TextInput, ImageInput   int
	TextOutput, ImageOutput int
	// Pieces is how many pictures or songs the call made.
	Pieces int
	// Seconds is the audio the engine made.
	Seconds float64
}

// CostGeneration returns the money cost of one media generation call: its
// tokens by kind, its pieces and its seconds of audio. Currency and the unpriced (ok=false) signal
// follow Cost exactly: an absent pair is unpriced, a listed pair with no price
// for what was used is a genuine zero.
func (p PricingConfig) CostGeneration(provider, model string, n GenerationCounts) (float64, string, bool) {
	mp, currency, ok := p.lookup(provider, model)
	if !ok {
		return 0, "", false
	}
	tokens := float64(n.TextInput)*mp.Input +
		float64(n.ImageInput)*orElse(mp.ImageInput, mp.Input) +
		float64(n.TextOutput)*mp.Output +
		float64(n.ImageOutput)*orElse(mp.ImageOutput, mp.Output)
	return tokens/1e6 + float64(n.Pieces)*mp.PerPiece + n.Seconds/60*mp.PerMinute, currency, true
}

// DefaultCurrency is the table's currency: what a price that names none is in,
// and what the money limits on media generation are in.
func (p PricingConfig) DefaultCurrency() string {
	if p.Currency == "" {
		return "USD"
	}
	return p.Currency
}

// CurrencyOf is the currency the pair is priced in, false for one with no price.
func (p PricingConfig) CurrencyOf(provider, model string) (string, bool) {
	_, currency, ok := p.lookup(provider, model)
	return currency, ok
}

// lookup finds the pair's prices and its currency (per-model, else the table
// default, else USD).
func (p PricingConfig) lookup(provider, model string) (ModelPrice, string, bool) {
	mp, ok := p.Models[provider+"/"+model]
	if !ok {
		return ModelPrice{}, "", false
	}
	currency := mp.Currency
	if currency == "" {
		currency = p.DefaultCurrency()
	}
	return mp, currency, true
}
