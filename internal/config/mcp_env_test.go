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
	cfg := mustLoadYAML(t, passEnvYAMLHead+"    pass_env: [GITHUB_TOKEN, HTTPS_PROXY]\n")
	if got := strings.Join(cfg.MCPServers["github"].PassEnv, ","); got != "GITHUB_TOKEN,HTTPS_PROXY" {
		t.Errorf("pass_env = %q", got)
	}
}

// A pass_env naming one of loomcycle's own secrets, a provider or tool key, or a
// variable the config itself names as a credential source refuses the load:
// those are the core's credentials, which a server must never get by name. So
// does a name that is not a variable name, and pass_env on an http server,
// where there is no child to pass it to.
func TestLoad_MCPPassEnvRefusesTheCoresSecrets(t *testing.T) {
	const own, suffix, key = " is one of loomcycle's own secrets", " is a loomcycle secret", " is a key loomcycle itself uses"
	for name, why := range map[string]string{
		"LOOMCYCLE_SECRET_KEY": own, "LOOMCYCLE_AUTH_TOKEN": own, "LOOMCYCLE_PG_DSN": own, "PG_DSN": own, "OTEL_EXPORTER_OTLP_HEADERS": own,
		"LOOMCYCLE_SOME_FUTURE_TOKEN": suffix,
		"ANTHROPIC_API_KEY":           key, "OPENAI_API_KEY": key, "DEEPSEEK_API_KEY": key, "BRAVE_API_KEY": key,
		"MY_GATEWAY_KEY": key, // the gateway's api_key_env
		`"NOT A NAME"`:   " is not an environment variable name",
	} {
		t.Run(name, func(t *testing.T) {
			refuseOn(t, passEnvYAMLHead, "    pass_env: ["+name+"]\n", "mcp_servers.github: pass_env: "+name+why)
		})
	}
	refuseYAML(t, yamlDefaults+"mcp_servers:\n  remote: { transport: http, url: https://mcp.example.com, pass_env: [HTTPS_PROXY] }\n",
		"mcp_servers.remote: pass_env applies only to a stdio server")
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
	mustLoadYAML(t, passEnvYAMLHead+entry)
	aws := strings.Replace(passEnvYAMLHead, "mcp_servers:", `  bedrock-mantle: { driver: openai, base_url: "https://bedrock-mantle.eu-central-1.api.aws/v1", auth: {type: aws_sigv4, region: eu-central-1} }
mcp_servers:`, 1)
	refuseYAML(t, aws+entry, "AWS_SECRET_ACCESS_KEY")
}

// TestLoad_MCPUnattributedEnvRefusedUnlessOptedOut pins the default and the
// parse of LOOMCYCLE_MCP_REFUSE_UNATTRIBUTED_ENV: unset, empty, "1" and an
// unrecognised value all refuse (the opt-out stays off — a typo must not
// re-open the dial); only an explicit false-ish value opts out.
func TestLoad_MCPUnattributedEnvRefusedUnlessOptedOut(t *testing.T) {
	const name = "LOOMCYCLE_MCP_REFUSE_UNATTRIBUTED_ENV"

	cases := []struct {
		value   string
		unset   bool
		dialing bool
	}{
		{unset: true, dialing: false},
		{value: "", dialing: false},
		{value: "1", dialing: false},
		{value: "true", dialing: false},
		{value: "maybe", dialing: false},
		{value: "0", dialing: true},
		{value: "false", dialing: true},
		{value: " OFF ", dialing: true},
	}
	for _, c := range cases {
		label := c.value
		if c.unset {
			label = "<unset>"
		}
		t.Run(label, func(t *testing.T) {
			t.Setenv(name, c.value)
			if c.unset {
				if err := os.Unsetenv(name); err != nil {
					t.Fatal(err)
				}
			}
			if got := mustLoadYAML(t, yamlDefaults).Env.MCPDialUnattributedEnv; got != c.dialing {
				t.Errorf("%s=%q: MCPDialUnattributedEnv = %v, want %v", name, label, got, c.dialing)
			}
		})
	}
}
