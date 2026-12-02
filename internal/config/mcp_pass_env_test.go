package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const passEnvYAMLHead = `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
agents:
  default: { model: claude-sonnet-4-6 }
providers:
  my-gateway: { driver: openai, base_url: "https://gw.example.com/v1", api_key_env: MY_GATEWAY_KEY }
mcp_servers:
  github:
    transport: stdio
    command: npx
`

// pass_env reaches a stdio server's config as written: a host variable a
// server needs (its own token, a proxy setting) is named, not inherited.
func TestLoad_MCPPassEnvReachesTheServer(t *testing.T) {
	cfg, err := loadYAMLString(t, passEnvYAMLHead+"    pass_env: [GITHUB_TOKEN, HTTPS_PROXY]\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.MCPServers["github"].PassEnv, ","); got != "GITHUB_TOKEN,HTTPS_PROXY" {
		t.Errorf("pass_env = %q", got)
	}
}

// A pass_env naming one of loomcycle's own secrets, a provider or tool key,
// or a variable the config itself names as a credential source refuses the
// load: those are the core's credentials, which a server must never get by
// name. So does a name that is not a variable name, and pass_env on an http
// server, where there is no child to pass it to.
func TestLoad_MCPPassEnvRefusesTheCoresSecrets(t *testing.T) {
	for _, tc := range []struct{ entry, want string }{
		{"    pass_env: [LOOMCYCLE_SECRET_KEY]\n", "LOOMCYCLE_SECRET_KEY"},
		{"    pass_env: [LOOMCYCLE_AUTH_TOKEN]\n", "LOOMCYCLE_AUTH_TOKEN"},
		{"    pass_env: [LOOMCYCLE_PG_DSN]\n", "LOOMCYCLE_PG_DSN"},
		{"    pass_env: [PG_DSN]\n", "PG_DSN"},
		{"    pass_env: [LOOMCYCLE_SOME_FUTURE_TOKEN]\n", "LOOMCYCLE_SOME_FUTURE_TOKEN"},
		{"    pass_env: [ANTHROPIC_API_KEY]\n", "ANTHROPIC_API_KEY"},
		{"    pass_env: [OPENAI_API_KEY]\n", "OPENAI_API_KEY"},
		{"    pass_env: [DEEPSEEK_API_KEY]\n", "DEEPSEEK_API_KEY"},
		{"    pass_env: [BRAVE_API_KEY]\n", "BRAVE_API_KEY"},
		{"    pass_env: [OTEL_EXPORTER_OTLP_HEADERS]\n", "OTEL_EXPORTER_OTLP_HEADERS"},
		{"    pass_env: [MY_GATEWAY_KEY]\n", "MY_GATEWAY_KEY"},
		{"    pass_env: [\"NOT A NAME\"]\n", "NOT A NAME"},
	} {
		_, err := loadYAMLString(t, passEnvYAMLHead+tc.entry)
		if err == nil || !strings.Contains(err.Error(), "mcp_servers.github") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want a refusal naming the server and %s", strings.TrimSpace(tc.entry), err, tc.want)
		}
	}

	http := `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
agents:
  default: { model: claude-sonnet-4-6 }
mcp_servers:
  remote:
    transport: http
    url: https://mcp.example.com
    pass_env: [HTTPS_PROXY]
`
	if _, err := loadYAMLString(t, http); err == nil || !strings.Contains(err.Error(), "pass_env") {
		t.Errorf("pass_env on an http server: err = %v, want a refusal", err)
	}
}

// providerKeyEnvNames holds every provider or tool key loomcycle reads under a
// fixed name: each "<NAME>_API_KEY" string in the provider drivers, the search
// drivers and the config is in the set, so a new driver's default key name
// cannot be passed to an MCP server by pass_env.
func TestProviderKeyEnvNames_CoversTheKeysTheConfigReads(t *testing.T) {
	re := regexp.MustCompile(`"([A-Z][A-Z0-9_]*_API_KEY)"`)
	scanned := 0
	for _, dir := range []string{".", "../providers", "../search"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			scanned++
			for _, m := range re.FindAllStringSubmatch(string(b), -1) {
				if !strings.HasPrefix(m[1], "LOOMCYCLE_") && !providerKeyEnvNames[m[1]] {
					t.Errorf("%s names the key %s, which providerKeyEnvNames lacks: add it, so pass_env can never hand it to an MCP server", path, m[1])
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if scanned == 0 {
		t.Fatal("scanned no source files — the census is inert")
	}
}

// A provider that signs with AWS credentials makes loomcycle's own AWS
// secrets refused in pass_env; without one they are a server's to share.
func TestLoad_MCPPassEnvRefusesAWSSecretsWhileAProviderUsesThem(t *testing.T) {
	entry := "    pass_env: [AWS_SECRET_ACCESS_KEY]\n"
	if _, err := loadYAMLString(t, passEnvYAMLHead+entry); err != nil {
		t.Fatalf("no provider uses AWS auth: %v", err)
	}
	aws := strings.Replace(passEnvYAMLHead, "mcp_servers:", `  bedrock-mantle: { driver: openai, base_url: "https://bedrock-mantle.eu-central-1.api.aws/v1", auth: {type: aws_sigv4, region: eu-central-1} }
mcp_servers:`, 1)
	if _, err := loadYAMLString(t, aws+entry); err == nil || !strings.Contains(err.Error(), "AWS_SECRET_ACCESS_KEY") {
		t.Errorf("err = %v, want a refusal naming AWS_SECRET_ACCESS_KEY", err)
	}
}
