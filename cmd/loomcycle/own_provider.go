package main

import (
	"crypto/tls"
	"time"

	lchttp "github.com/denn-gubsky/loomcycle/internal/api/http"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/providerbuild"
	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// ownProviderBuilder makes the drivers of tenants' own providers (RFC IU).
// tlsConfig is nil outside tests.
func ownProviderBuilder(key func(tenant, name, baseURL string) providers.KeySource, privateHosts []string, tlsConfig *tls.Config) lchttp.OwnProviderBuilder {
	return func(tenant, id string, p modelconfig.OwnProvider) (providers.Provider, error) {
		o := providerbuild.Own{
			ID: id, Driver: p.Driver, BaseURL: p.BaseURL,
			MaxContextTokens: p.MaxContextTokens,
			HeaderTimeout:    time.Duration(p.HeaderTimeoutMs) * time.Millisecond,
			IdleTimeout:      time.Duration(p.IdleTimeoutMs) * time.Millisecond,
			PrivateHosts:     privateHosts,
			TLS:              tlsConfig,
		}
		if p.Credential != "" {
			o.Key = key(tenant, p.Credential, p.BaseURL)
		}
		return providerbuild.OwnProvider(o)
	}
}
