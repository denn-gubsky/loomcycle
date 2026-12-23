package providerbuild

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// Own is a provider a tenant brought (RFC IU §6): an endpoint whose address the
// tenant chose, so every call to it goes out through a guarded client, with a
// key from the one source given here.
type Own struct {
	ID, Driver, BaseURL string
	// Key yields the key for a call. Nil is an endpoint that takes none.
	Key providers.KeySource

	// Zero is the driver's window and the server's timeouts.
	MaxContextTokens           int
	HeaderTimeout, IdleTimeout time.Duration
	// PrivateHosts is the operator's private-host allowlist, the only way an
	// internal address can be reached.
	PrivateHosts []string
	// TLS is nil outside tests.
	TLS *tls.Config
}

// maxOwnResponse bounds one response of a tenant's endpoint. A model's answer
// is far smaller; an endpoint that streams without end would otherwise fill the
// memory every tenant shares.
const maxOwnResponse = 64 << 20

// OwnProvider builds the driver of a tenant's own provider.
func OwnProvider(o Own) (providers.Provider, error) {
	base, err := url.Parse(o.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("provider %q: base_url: %w", o.ID, err)
	}
	header, idle := o.HeaderTimeout, o.IdleTimeout
	if header <= 0 {
		header = config.ProviderHeaderTimeoutMS * time.Millisecond
	}
	if idle <= 0 {
		idle = config.ProviderIdleTimeoutMS * time.Millisecond
	}
	key := o.Key
	if key == nil {
		// Said to be the tenant's all the same: a call that costs the operator
		// nothing must not be priced or counted as the operator's.
		key = func(context.Context) (providers.CredentialResolution, error) {
			return providers.CredentialResolution{Scope: "tenant"}, nil
		}
	}
	do := providers.DriverOptions{
		ID:         o.ID,
		BaseURL:    strings.TrimRight(o.BaseURL, "/"),
		KeySource:  key,
		StreamOpts: streamhttp.Options{HeaderTimeout: header, IdleTimeout: idle},
		HTTPClient: ownClient(o, base, header),
		Options:    map[string]any{},
		Logger:     slog.Default(),
	}
	if n := o.MaxContextTokens; n > 0 {
		do.Capabilities = &providers.CapabilityPatch{MaxContextTokens: &n}
		if o.Driver == "ollama" {
			// Ollama cuts a prompt at its own default unless it is told.
			do.Options["num_ctx"] = n
		}
	}
	p, err := providers.NewDriver(o.Driver, do)
	if err != nil {
		return nil, fmt.Errorf("provider %q: %w", o.ID, err)
	}
	return ownProvider{p}, nil
}

// ErrOwnRedirect stops a redirect of a tenant's endpoint. Its address was
// checked, and its key given out, for that address alone.
var ErrOwnRedirect = errors.New("the provider answered with a redirect, which is not followed: set base_url to the final address")

func ownClient(o Own, base *url.URL, header time.Duration) *http.Client {
	return &http.Client{
		// No Proxy: a proxy would be the one to look the name up, and the guard
		// would judge the proxy's address instead of the endpoint's.
		Transport: boundedTransport{base: base, inner: &http.Transport{
			DialContext:           netguard.GuardedDialContext(false, o.PrivateHosts),
			TLSClientConfig:       o.TLS,
			ForceAttemptHTTP2:     true,
			ResponseHeaderTimeout: header,
			TLSHandshakeTimeout:   10 * time.Second,
			MaxIdleConns:          10,
			IdleConnTimeout:       90 * time.Second,
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return ErrOwnRedirect },
	}
}

// boundedTransport refuses a request that is not https or not under base, and
// cuts a response at maxOwnResponse. A credential may be restricted to a path of
// a host it shares, and a model's name goes into some drivers' paths.
type boundedTransport struct {
	base  *url.URL
	inner *http.Transport
}

func (t boundedTransport) under(u *url.URL) bool {
	at := strings.TrimRight(t.base.Path, "/")
	return u.Host == t.base.Host && u.User == nil && path.Clean(u.Path) == u.Path && strings.HasPrefix(u.Path, at+"/")
}

func (t boundedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" {
		return nil, errors.New("a tenant's provider is called over https only")
	}
	if !t.under(r.URL) {
		return nil, errors.New("the request is not under the provider's base_url")
	}
	if sent, ok := r.Context().Value(sentBytes{}).(*atomic.Int64); ok && r.ContentLength > 0 {
		sent.Add(r.ContentLength)
	}
	resp, err := t.inner.RoundTrip(r)
	if err == nil {
		resp.Body = &boundedBody{ReadCloser: resp.Body, left: maxOwnResponse}
	}
	return resp, err
}

// WithoutHeaderTimeout is t for a call whose answer begins only when the work is
// done, such as a transcription (streamhttp.PatientTransport).
func (t boundedTransport) WithoutHeaderTimeout() http.RoundTripper {
	inner := t.inner.Clone()
	inner.ResponseHeaderTimeout = 0
	return boundedTransport{base: t.base, inner: inner}
}

type boundedBody struct {
	io.ReadCloser
	left int64
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, fmt.Errorf("the provider's answer is longer than %d MiB", maxOwnResponse>>20)
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	return n, err
}

// ownProvider is the driver of a tenant's endpoint, which says itself how much
// each call used. Those numbers are spent from budgets that other tenants share
// (the operator's), so no more is believed than the call can have used.
type ownProvider struct{ providers.Provider }

// Unwrap returns the driver (providers.Unwrapper).
func (p ownProvider) Unwrap() providers.Provider { return p.Provider }

type sentBytes struct{} // ctx key: *atomic.Int64, the request bytes of a call

const (
	// A token is at least a byte of the request; the rest is what a server's own
	// prompt template adds.
	ownTemplateTokens = 8 << 10
	// The most one answer is taken to be where the call set no limit of its own:
	// reasoning is counted and not always sent, so the answer's size says little.
	maxOwnOutputTokens = 256 << 10
)

func (p ownProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	var sent atomic.Int64
	in, err := p.Provider.Call(context.WithValue(ctx, sentBytes{}, &sent), req)
	if err != nil {
		return nil, err
	}
	out := make(chan providers.Event)
	safego.Go(ctx, "own provider usage", func() {
		defer close(out)
		for ev := range in {
			if ev.Usage != nil {
				ev.Usage = believable(*ev.Usage, sent.Load(), req)
			}
			select {
			case out <- ev:
			case <-ctx.Done():
				for range in { // the driver closes it once ctx has ended
				}
				return
			}
		}
	})
	return out, nil
}

func believable(u providers.Usage, sent int64, req providers.Request) *providers.Usage {
	left := int(sent) + ownTemplateTokens
	take := func(n int) int {
		n = max(0, min(n, left))
		left -= n
		return n
	}
	u.InputTokens = take(u.InputTokens)
	u.CacheReadTokens = take(u.CacheReadTokens)
	u.CacheCreationTokens = take(u.CacheCreationTokens)
	u.CacheCreationLong = max(0, min(u.CacheCreationLong, u.CacheCreationTokens))
	u.CacheCreation5m = u.CacheCreationTokens - u.CacheCreationLong
	most := maxOwnOutputTokens
	if req.MaxTokens > 0 {
		most = req.MaxTokens
	}
	u.OutputTokens = max(0, min(u.OutputTokens, most))
	// The name it was asked for by, which its price is under. Some servers answer
	// with another name, or none.
	u.Model = req.Model
	// The tenant's prices say what a call cost, or nothing does.
	u.ProviderReportedCost, u.ProviderCostCurrency = 0, ""
	return &u
}
