package config

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"
)

// envNameRe is a shell variable name.
var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// providerKeyEnvNames are the provider and tool keys loomcycle reads from its
// own environment under a fixed name (a config's api_key_env may name
// others; CredentialEnvNames collects those). Kept complete by
// TestProviderKeyEnvNames_CoversTheKeysTheConfigReads.
var providerKeyEnvNames = map[string]bool{
	"ANTHROPIC_API_KEY": true,
	"OPENAI_API_KEY":    true,
	"DEEPSEEK_API_KEY":  true,
	"GEMINI_API_KEY":    true,
	"OLLAMA_API_KEY":    true,
	"VOYAGE_API_KEY":    true,
	"BRAVE_API_KEY":     true,
	"SERPER_API_KEY":    true,
	"EXA_API_KEY":       true,
	"TAVILY_API_KEY":    true,
	"VLLM_API_KEY":      true,
	"LLAMACPP_API_KEY":  true,
}

// ValidatePassEnv refuses a stdio MCP server's pass_env that names a variable
// the server must never get from loomcycle's environment: one of loomcycle's
// own secrets (the infra set, a declared principal's bearer, any LOOMCYCLE_
// name the secret-name rule classifies as a secret), the OTLP collector
// headers, a provider or tool key read under its fixed name, or a name in
// credentialEnvs (the config's own credential sources, CredentialEnvNames).
// A name that is not a variable name is refused too.
//
// credentialEnvs must be the config's CredentialEnvNames: a forward-auth gate's
// secret that is in use is refused by it alone.
//
// A server's own secret (a GITHUB_TOKEN for a GitHub server) is the case
// pass_env exists for, so a secret-looking name alone is not refused: only
// the core's credentials are.
func ValidatePassEnv(names []string, credentialEnvs map[string]bool) error {
	for _, name := range names {
		up := strings.ToUpper(name)
		switch {
		case !envNameRe.MatchString(name):
			return fmt.Errorf("pass_env: %q is not an environment variable name", name)
		// The names in use are registered by now (validateAccess ran), or in
		// credentialEnvs, below. An onlyLateSecret name that is in neither was
		// replaced by a later layer, and the caller warns about it.
		case IsInfraSecretEnv(name) && !onlyLateSecret(name) || IsCollectorHeaderEnvName(name):
			return fmt.Errorf("pass_env: %s is one of loomcycle's own secrets and is never passed to an MCP server", name)
		case strings.HasPrefix(up, "LOOMCYCLE_") && IsSecretEnvName(name):
			return fmt.Errorf("pass_env: %s is a loomcycle secret (a LOOMCYCLE_ name with a secret suffix) and is never passed to an MCP server", name)
		case providerKeyEnvNames[up] || credentialEnvs[name]:
			return fmt.Errorf("pass_env: %s is a key loomcycle itself uses (a provider, tool or other configured credential) and is never passed to an MCP server; give the server its own variable in env: instead", name)
		}
	}
	return nil
}

// CredentialEnvNames returns every environment variable name the config names
// as the source of a credential: each non-empty string field whose yaml key
// ends in _env (api_key_env, token_env, secret_env, signing_secret_env, …) and
// each value of a map whose yaml key ends in _from_env, anywhere in the
// config. Found by walking the config, so a credential source added later is
// covered without a list to keep.
func (c *Config) CredentialEnvNames() map[string]bool {
	out := map[string]bool{}
	collectCredentialEnvs(reflect.ValueOf(c), out)
	return out
}

func collectCredentialEnvs(v reflect.Value, out map[string]bool) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			collectCredentialEnvs(v.Elem(), out)
		}
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			fv := v.Field(i)
			key, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			switch {
			case strings.HasSuffix(key, "_from_env") && fv.Kind() == reflect.Map && fv.Type().Elem().Kind() == reflect.String:
				for _, k := range fv.MapKeys() {
					if s := strings.TrimSpace(fv.MapIndex(k).String()); s != "" {
						out[s] = true
					}
				}
			case strings.HasSuffix(key, "_env") && fv.Kind() == reflect.String:
				if s := strings.TrimSpace(fv.String()); s != "" {
					out[s] = true
				}
			default:
				collectCredentialEnvs(fv, out)
			}
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			collectCredentialEnvs(v.MapIndex(k), out)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			collectCredentialEnvs(v.Index(i), out)
		}
	}
}
