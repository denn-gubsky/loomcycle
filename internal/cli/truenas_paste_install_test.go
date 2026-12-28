package cli

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// The TrueNAS paste install is a compose file plus the secrets its guide tells
// the operator to create. These tests load that exact environment through the
// config check, so a compose setting that needs a secret the guide never
// mentions fails here and not on the operator's first start.

// heredocSecrets matches the Phase 4 command that writes the secrets file. It
// is the one list of documented secrets.
var heredocSecrets = regexp.MustCompile(`(?s)cat > \S*/loomcycle\.secrets\.env <<'EOF'\n(.*?)\nEOF`)

var phase5Compose = regexp.MustCompile("(?s)\n## Phase 5 .*?\n```yaml\n(.*?)\n```")

func truenasFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "truenas", name))
	if err != nil {
		t.Fatalf("read deploy/truenas/%s: %v", name, err)
	}
	return string(data)
}

// documentedSecretNames lists the variables the Phase 4 secrets file holds.
func documentedSecretNames(t *testing.T) []string {
	t.Helper()
	m := heredocSecrets.FindStringSubmatch(truenasFile(t, "INSTALL.md"))
	if m == nil {
		t.Fatal("INSTALL.md: the command that writes loomcycle.secrets.env was not found")
	}
	var names []string
	for _, l := range strings.Split(m[1], "\n") {
		if name, _, ok := strings.Cut(l, "="); ok && !strings.HasPrefix(l, "#") {
			names = append(names, name)
		}
	}
	if len(names) < 4 {
		t.Fatalf("INSTALL.md: only %v in the secrets file; the test is not reading it", names)
	}
	return names
}

// dummySecret makes a throwaway value in the form the guide asks for.
func dummySecret(t *testing.T, name string) string {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	switch {
	case name == "LOOMCYCLE_SECRET_KEY":
		return base64.StdEncoding.EncodeToString(raw)
	case strings.HasSuffix(name, "_DSN"):
		return "postgres://u:p@localhost:5432/db?sslmode=disable"
	}
	return hex.EncodeToString(raw)
}

func TestTrueNASPasteInstall_TheDocumentedEnvPassesTheConfigCheck(t *testing.T) {
	m := phase5Compose.FindStringSubmatch(truenasFile(t, "INSTALL.md"))
	if m == nil {
		t.Fatal("INSTALL.md: the Phase 5 compose block was not found")
	}
	const plain, browser = "loomcycle.overlay.example.yaml", "loomcycle.overlay.browser.example.yaml"
	composes := []struct{ name, body, overlay string }{
		{"docker-compose.yaml", truenasFile(t, "docker-compose.yaml"), plain},
		{"INSTALL.md Phase 5", m[1], plain},
		{"docker-compose.browser.yaml", truenasFile(t, "docker-compose.browser.yaml"), browser},
	}
	secrets := documentedSecretNames(t)

	for _, c := range composes {
		name, body, overlay := c.name, c.body, truenasFile(t, c.overlay)
		t.Run(name, func(t *testing.T) {
			var compose struct {
				Services map[string]struct {
					Environment map[string]string `yaml:"environment"`
				} `yaml:"services"`
			}
			if err := yaml.Unmarshal([]byte(body), &compose); err != nil {
				t.Fatalf("parse: %v", err)
			}
			env := compose.Services["loomcycle"].Environment
			if env["LOOMCYCLE_PRESETS"] == "" {
				t.Fatal("the loomcycle service has no LOOMCYCLE_PRESETS; the test is not reading it")
			}

			isolateLayerEnv(t)
			for _, kv := range os.Environ() {
				if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "LOOMCYCLE_") {
					t.Setenv(k, "")
				}
			}
			for k, v := range env {
				t.Setenv(k, v)
			}
			for _, k := range secrets {
				t.Setenv(k, dummySecret(t, k))
			}
			// The mounts exist only in the container.
			dir := t.TempDir()
			local := strings.NewReplacer("/mnt/work", t.TempDir(), "/mnt/dynamic", t.TempDir()).Replace(overlay)
			writeYAML(t, filepath.Join(dir, "loomcycle.yaml"), local)
			t.Setenv("LOOMCYCLE_CONFIG_DIR", dir)

			stack, err := AssembleConfigStack(nil, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := config.LoadLayers(stack.Layers...); err != nil {
				t.Fatalf("an install that follows the guide does not start: %v", err)
			}
		})
	}
}

// Both paste composes open with a summary of what goes in the secrets file. It
// names every loomcycle variable the guide puts there.
func TestTrueNASPasteInstall_ComposeHeadersNameTheDocumentedSecrets(t *testing.T) {
	secrets := documentedSecretNames(t)
	for _, file := range []string{"docker-compose.yaml", "docker-compose.browser.yaml"} {
		header, _, ok := strings.Cut(truenasFile(t, file), "\nname: loomcycle")
		if !ok {
			t.Fatalf("%s: the header was not found", file)
		}
		for _, name := range secrets {
			if strings.HasPrefix(name, "LOOMCYCLE_") && !strings.Contains(header, name) {
				t.Errorf("%s: the header does not name %s", file, name)
			}
		}
	}
}
