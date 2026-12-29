package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/keyrotation"
	"github.com/denn-gubsky/loomcycle/internal/keyrotation/keyrotationtest"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
)

// secretsCmdEnv isolates the command from the host as tokensTestEnv does, and
// opens an empty database the command will find. The handle stays open, as a
// running server's is.
func secretsCmdEnv(t *testing.T, current, previous string) (store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	for _, k := range []string{
		"LOOMCYCLE_PRESETS", "LOOMCYCLE_CONFIG_DIR", "LOOMCYCLE_PG_DSN", "LOOMCYCLE_REPLICA_ID",
		"LOOMCYCLE_OPERATOR_TOKEN_PEPPER", "XDG_CONFIG_HOME", "LOOMCYCLE_ACL", "LOOMCYCLE_AUDIT_STORE",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("HOME", dir)
	t.Setenv("LOOMCYCLE_DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("LOOMCYCLE_SECRET_KEY", current)
	t.Setenv("LOOMCYCLE_SECRET_KEY_PREVIOUS", previous)
	cfgPath := filepath.Join(dir, "loomcycle.yaml")
	if err := os.WriteFile(cfgPath, []byte("storage:\n  backend: sqlite\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := storesqlite.Open(filepath.Join(dir, "data", "loomcycle.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, cfgPath
}

func runSecretsForTest(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := runSecrets(args, &out, &errb)
	return code, out.String(), errb.String()
}

func wantNoneOf(t *testing.T, what, text string, private []string) {
	t.Helper()
	for _, p := range private {
		if strings.Contains(text, p) {
			t.Errorf("%s carries %q:\n%s", what, p, text)
		}
	}
}

func TestSecretsStatus_SaysWhatNeedsThePreviousKeyAndPrintsNoSecret(t *testing.T) {
	a, b := keyrotationtest.Key('a'), keyrotationtest.Key('b')
	st, cfgPath := secretsCmdEnv(t, b, a)
	rows := keyrotationtest.Fill(t, st, a, "old")

	code, out, errOut := runSecretsForTest("status", "--config", cfgPath)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	keys := keyrotationtest.Keys(t, b, a)
	for _, want := range []string{
		"current key:  " + keys.CurrentID(), "previous key: " + keys.PreviousID(),
		"The previous key is still needed:", "Sealed values are left.", "Tokens (1), passwords (1) and recovery codes (2) are left.",
		"The audit chain still needs the previous key.", "Run with --list",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	wantNoneOf(t, "the output", out+errOut, rows.Private(a, b))

	code, jsonOut, errOut := runSecretsForTest("status", "--config", cfgPath, "--json", "--check")
	if code != 1 {
		t.Errorf("--check with work left: exit %d, want 1", code)
	}
	var got keyrotation.Status
	if err := json.Unmarshal([]byte(jsonOut), &got); err != nil || len(got.Needs) != 3 {
		t.Errorf("--json: needs = %v err=%v\n%s", got.Needs, err, jsonOut)
	}
	wantNoneOf(t, "--json", jsonOut+errOut, rows.Private(a, b))

	// --list adds the names an operator acts on, quoted, and nothing else.
	_, listed, _ := runSecretsForTest("status", "--config", cfgPath, "--list")
	for _, want := range []string{`operator_tokens: "` + rows.TokenDefID + `"`, `passwords: tenant "` + keyrotationtest.Tenant + `" subject "` + rows.Subject + `"`} {
		if !strings.Contains(listed, want) {
			t.Errorf("--list lacks %q:\n%s", want, listed)
		}
	}
	wantNoneOf(t, "--list", listed, []string{a, b, rows.Secret, rows.Token, rows.Password, rows.Plain, "ciphertext", "p1:", "pw1:"})
}

func TestSecretsStatus_SaysWhenThePreviousKeyCanGo(t *testing.T) {
	a, b := keyrotationtest.Key('a'), keyrotationtest.Key('b')
	st, cfgPath := secretsCmdEnv(t, b, a)
	code, out, _ := runSecretsForTest("status", "--config", cfgPath, "--check")
	if code != 0 || !strings.Contains(out, "The previous key is no longer needed by this database.") {
		t.Fatalf("nothing under the previous key: exit %d\n%s", code, out)
	}
	// One old audit signature is enough to keep it.
	keyrotationtest.Record(t, st, a, 1)
	code, out, _ = runSecretsForTest("status", "--config", cfgPath, "--check")
	if code != 1 || strings.Contains(out, "no longer needed") || !strings.Contains(out, "The audit chain still needs the previous key.") {
		t.Fatalf("old audit rows: exit %d\n%s", code, out)
	}
	// Rows of a key nobody configured are reported, and no advice to drop a key follows.
	t.Setenv("LOOMCYCLE_SECRET_KEY_PREVIOUS", "")
	_, out, _ = runSecretsForTest("status", "--config", cfgPath)
	if !strings.Contains(out, "previous key: not set") || !strings.Contains(out, "unknown key do not open") || strings.Contains(out, "no longer needed") {
		t.Fatalf("no previous key:\n%s", out)
	}
}

func TestSecretsStatus_NamesARestartOverlap(t *testing.T) {
	a, b := keyrotationtest.Key('a'), keyrotationtest.Key('b')
	st, cfgPath := secretsCmdEnv(t, b, a)
	keyrotationtest.Record(t, st, b, 1)
	keyrotationtest.Record(t, st, a, 2)
	_, out, _ := runSecretsForTest("status", "--config", cfgPath)
	if !strings.Contains(out, "2 audit rows in 1 chains are signed with the previous key after rows signed with the current one") {
		t.Fatalf("the overlap is not reported:\n%s", out)
	}
}

func TestSecretsStatus_RefusesWithoutTheServersKeyOrDatabase(t *testing.T) {
	_, cfgPath := secretsCmdEnv(t, "", "")
	if code, _, errOut := runSecretsForTest("status", "--config", cfgPath); code != 2 || !strings.Contains(errOut, "LOOMCYCLE_SECRET_KEY is not set") {
		t.Errorf("no key: exit %d (%s), want 2", code, errOut)
	}
	t.Setenv("LOOMCYCLE_SECRET_KEY", keyrotationtest.Key('a'))
	missing := filepath.Join(t.TempDir(), "elsewhere")
	t.Setenv("LOOMCYCLE_DATA_DIR", missing)
	if code, _, errOut := runSecretsForTest("status", "--config", cfgPath); code != 2 || !strings.Contains(errOut, "no database at") {
		t.Errorf("no database: exit %d (%s), want 2", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(missing, "loomcycle.db")); err == nil {
		t.Error("the refusal created a database")
	}
	for _, args := range [][]string{nil, {"rotate"}, {"status", "extra"}, {"status", "--nope"}} {
		if code, _, _ := runSecretsForTest(args...); code != 2 {
			t.Errorf("secrets %v: exit %d, want 2", args, code)
		}
	}
}

// A key pasted in the wrong place must not reach stderr, which is often a log.
func TestSecrets_NeverRepeatsWhatWasTyped(t *testing.T) {
	_, cfgPath := secretsCmdEnv(t, keyrotationtest.Key('b'), keyrotationtest.Key('a'))
	const key = "cGFzdGVkLWJ5LW1pc3Rha2UtbWFzdGVyLWtleS0wMDA="
	for _, args := range [][]string{
		{key}, {"status", key}, {"status", "--config", cfgPath, key}, {"status", "--" + key}, {"status", "-" + key},
		{"status", "--json=" + key}, {"status", "--check=" + key}, {"status", "--list", key, "--json"}, {"status", "--=" + key},
		{"reseal", key}, {"reseal", "--server-key", "0000000000000000", key}, {"reseal", "--" + key}, {"reseal", "--json=" + key},
	} {
		code, out, errOut := runSecretsForTest(args...)
		if code != 2 || !strings.Contains(errOut, "Usage: loomcycle secrets") {
			t.Errorf("%d arguments, form %q: exit %d %q, want 2 and the usage", len(args), strings.ReplaceAll(args[len(args)-1], key, "KEY"), code, errOut)
		}
		if strings.Contains(out+errOut, "cGFzdGVk") {
			t.Errorf("form %q: the key was printed", strings.ReplaceAll(strings.Join(args, " "), key, "KEY"))
		}
	}
	if code, _, errOut := runSecretsForTest("status", "--help"); code != 2 || !strings.Contains(errOut, "-check") {
		t.Errorf("--help: exit %d %q, want the flags", code, errOut)
	}
}

func TestSecretsStatus_TellsARetiredCryptoVersionFromWork(t *testing.T) {
	var b strings.Builder
	printSecretsStatus(&b, keyrotation.Status{PreviousKey: "p", Retired: keyrotation.RetiredVersions{Previous: 2, Other: 1}}, nil, false)
	for _, want := range []string{"2 retired versions under the previous key and 1 under an unknown one", "op=delete_version", "no longer needed"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, b.String())
		}
	}
}

func TestLogSecretKeyRotation_NamesBothKeyIDsOnlyDuringARotation(t *testing.T) {
	a, b := keyrotationtest.Key('a'), keyrotationtest.Key('b')
	keys := keyrotationtest.Keys(t, b, a)
	line := captureBootLog(t, func() { logSecretKeyRotation(b, a) })
	for _, want := range []string{"loomcycle secrets status", keys.CurrentID(), keys.PreviousID()} {
		if !strings.Contains(line, want) {
			t.Errorf("boot line lacks %q: %s", want, line)
		}
	}
	wantNoneOf(t, "the boot line", line, []string{a, b})
	if quiet := captureBootLog(t, func() { logSecretKeyRotation(b, ""); logSecretKeyRotation("", "") }); quiet != "" {
		t.Errorf("no previous key: logged %q, want nothing", quiet)
	}
	if same := captureBootLog(t, func() { logSecretKeyRotation(a, a) }); !strings.Contains(same, "same key") {
		t.Errorf("one key set twice: logged %q, want a warning", same)
	}
}

// The status is read-only: a second handle sees the same rows after it.
func TestSecretsStatus_WritesNothing(t *testing.T) {
	a, b := keyrotationtest.Key('a'), keyrotationtest.Key('b')
	st, cfgPath := secretsCmdEnv(t, b, a)
	keyrotationtest.Fill(t, st, a, "old")
	before, err := st.CredentialDefListAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runSecretsForTest("status", "--config", cfgPath); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	after, err := st.CredentialDefListAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	x, _ := json.Marshal(before)
	y, _ := json.Marshal(after)
	if !bytes.Equal(x, y) {
		t.Error("status changed the credential rows")
	}
}
