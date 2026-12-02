package stdio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// spawnEnv starts a child that writes its environment to a file and returns
// what it wrote.
func spawnEnv(t *testing.T, passEnv, env []string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "env")
	c, err := Spawn(Config{
		Command: "/bin/sh",
		Args:    []string{"-c", `env > "$ENV_OUT"; cat >/dev/null`},
		Env:     append([]string{"ENV_OUT=" + out}, env...),
		PassEnv: passEnv,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if b, _ := os.ReadFile(out); strings.Contains(string(b), "ENV_OUT=") {
			return string(b)
		}
	}
	t.Fatal("the child never wrote its environment")
	return ""
}

// A stdio server starts from a scrubbed environment: PATH, the entries its
// definition sets, and the host variables its pass_env names. Nothing else
// of loomcycle's own environment reaches it — no provider key, no loomcycle
// secret, no OTEL_* setting — so a server that prints or ships its
// environment cannot hand them on. The collector headers never pass, even
// when named.
func TestSpawn_ChildGetsOnlyPathItsEnvAndPassEnv(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "probe-provider-key")
	t.Setenv("LOOMCYCLE_SECRET_KEY", "probe-loomcycle-secret")
	t.Setenv("LOOMCYCLE_PG_DSN", "postgres://probe-dsn")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "authorization=collector-secret")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector:4318")
	t.Setenv("STDIO_ENV_PROBE_DROPPED", "dropped")
	t.Setenv("STDIO_ENV_PROBE_PASSED", "passed")

	env := spawnEnv(t, []string{"STDIO_ENV_PROBE_PASSED", "OTEL_EXPORTER_OTLP_HEADERS"}, []string{"OTEL_SERVICE_NAME=my-server"})

	for _, leaked := range []string{"probe-provider-key", "probe-loomcycle-secret", "probe-dsn", "collector-secret",
		"OTEL_EXPORTER_OTLP_ENDPOINT", "STDIO_ENV_PROBE_DROPPED"} {
		if strings.Contains(env, leaked) {
			t.Errorf("child environment carries %q", leaked)
		}
	}
	for _, want := range []string{"PATH=", "STDIO_ENV_PROBE_PASSED=passed", "OTEL_SERVICE_NAME=my-server"} {
		if !strings.Contains(env, want) {
			t.Errorf("child environment lacks %q", want)
		}
	}
}

// A definition's own env entry is appended after the scrubbed host part, so
// it wins over a pass_env name of the same name: the last entry is the one
// a child reads.
func TestSpawn_DefinitionEnvWinsOverPassEnv(t *testing.T) {
	t.Setenv("STDIO_ENV_PROBE_BOTH", "from-host")
	env := spawnEnv(t, []string{"STDIO_ENV_PROBE_BOTH"}, []string{"STDIO_ENV_PROBE_BOTH=from-definition"})
	if !strings.Contains(env, "STDIO_ENV_PROBE_BOTH=from-definition") || strings.Contains(env, "from-host") {
		t.Errorf("child environment:\n%s\nwant the definition's value only", env)
	}
}
