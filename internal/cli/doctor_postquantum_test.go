package cli

import (
	"context"
	"crypto/tls"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

func TestDoctor_ReportsEachProvidersKeyExchange(t *testing.T) {
	orig := keyExchangeForDoctor
	t.Cleanup(func() { keyExchangeForDoctor = orig })
	keyExchangeForDoctor = func(_ context.Context, url string) (tls.CurveID, error) {
		switch url {
		case "https://pq.example/":
			return tls.X25519MLKEM768, nil
		case "https://old.example/":
			return tls.X25519, nil
		case "https://down.example/":
			return 0, errors.New("i/o timeout")
		}
		t.Errorf("asked %s", url)
		return 0, nil
	}
	withEnv(t, "K_SET", "x")
	withEnv(t, "K_UNSET", "")
	env := map[string]string{"pq": "K_SET", "old": "K_SET", "down": "K_SET", "plain": "K_SET", "nokey": "K_UNSET"}
	out, code := runDoctorWith(t, &stubConfig{
		providers: []string{"pq", "old", "down", "plain", "nokey"}, providerKeyEnv: env,
		endpoints: map[string]string{"pq": "https://user:pass@pq.example/v1?key=s", "old": "https://old.example", "down": "https://down.example",
			"plain": "http://plain.example", "nokey": "https://nokey.example"},
	})
	if code != 0 {
		t.Errorf("exit %d", code)
	}
	for _, want := range []string{
		"[PASS]  Key exchange pq       : X25519MLKEM768 (post-quantum)",
		"[WARN]  Key exchange old      : X25519, not post-quantum",
		"[WARN]  Key exchange down     : not checked: i/o timeout",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
}

func TestDoctor_CountsStoredKeysAQuantumComputerWouldBreak(t *testing.T) {
	for name, tc := range map[string]struct {
		stub   stubConfig
		want   string
		absent string
	}{
		"old recipient keys": {stubConfig{keyTypes: map[string]int{"aes-256-gcm": 3, "rsa-oaep-2048": 2, "ed25519": 1}},
			"[WARN]  Crypto keys           : 6 stored; crypto.post_quantum warn; signing keys a quantum computer could forge with: 1 ed25519 (sign new data with ml-dsa-65 where the other side can verify it); encryption keys a quantum computer could break: 2 rsa-oaep-2048", "3 aes"},
		"allowed":       {stubConfig{postQuantum: "allow", keyTypes: map[string]int{"x25519": 1}}, "[PASS]  Crypto keys", "could break"},
		"only safe":     {stubConfig{keyTypes: map[string]int{"mlkem768-x25519": 1}}, "[PASS]  Crypto keys           : 1 stored", "quantum computer"},
		"none":          {stubConfig{}, "[PASS]", "Crypto keys"},
		"store refuses": {stubConfig{keyTypesErr: errors.New("no")}, "[WARN]  Crypto keys           : not counted: no", ""},
	} {
		out, _ := runDoctorWith(t, &tc.stub)
		if !strings.Contains(out, tc.want) || tc.absent != "" && strings.Contains(out, tc.absent) {
			t.Errorf("%s: want %q and not %q in:\n%s", name, tc.want, tc.absent, out)
		}
	}
}

func TestStoredKeyTypes_CountsASQLiteStoreAndMakesNone(t *testing.T) {
	dir := t.TempDir()
	rc := &realConfig{cfg: &config.Config{}}
	rc.cfg.Env.DataDir = dir
	if got, err := rc.StoredKeyTypes(context.Background()); err != nil || got != nil {
		t.Fatalf("no store: %v, %v", got, err)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "*")); len(m) != 0 {
		t.Fatalf("the check created %v", m)
	}
	st, err := teststore.SQLite(t, filepath.Join(dir, "loomcycle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close() // open throughout, as under a running server
	for name, def := range map[string]string{
		"a": `{"usage":"crypto","key_type":"x25519"}`, "b": `{"usage":"crypto","key_type":"x25519"}`,
		"c": `{"usage":"crypto","key_type":"aes-256-gcm"}`, "d": `{"ct":"x"}`,
	} {
		if _, err := st.CredentialDefPut(context.Background(), credentialdef.Row{TenantID: "t", Scope: "tenant", Name: name, Backend: "local", Definition: []byte(def)}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := rc.StoredKeyTypes(context.Background())
	if err != nil || len(got) != 2 || got["x25519"] != 2 || got["aes-256-gcm"] != 1 {
		t.Errorf("counts = %v, %v", got, err)
	}
}

// A crashed server leaves its last writes in the WAL. doctor reads them and
// folds nothing into the database file.
func TestStoredKeyTypes_LeavesACrashedStoresFilesAlone(t *testing.T) {
	live, dir := t.TempDir(), t.TempDir()
	st, err := teststore.SQLite(t, filepath.Join(live, "loomcycle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CredentialDefPut(context.Background(), credentialdef.Row{TenantID: "t", Scope: "tenant", Name: "a", Backend: "local",
		Definition: []byte(`{"usage":"crypto","key_type":"x25519"}`)}); err != nil {
		t.Fatal(err)
	}
	files := []string{"loomcycle.db", "loomcycle.db-wal"}
	before := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(live, f))
		if err != nil {
			t.Fatal(err)
		}
		before[f] = string(b)
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rc := &realConfig{cfg: &config.Config{}}
	rc.cfg.Env.DataDir = dir
	got, err := rc.StoredKeyTypes(context.Background())
	if err != nil || got["x25519"] != 1 {
		t.Fatalf("counts = %v, %v", got, err)
	}
	for _, f := range files {
		if b, err := os.ReadFile(filepath.Join(dir, f)); err != nil || string(b) != before[f] {
			t.Errorf("%s changed (%v)", f, err)
		}
	}
}

func TestKeyExchange_AFailureDoesNotRepeatTheURL(t *testing.T) {
	_, err := keyExchangeForDoctor(context.Background(), "https://127.0.0.1:1/SEKRET")
	if err == nil || strings.Contains(err.Error(), "SEKRET") {
		t.Errorf("err = %v", err)
	}
}
