package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/keyrotation"
	"github.com/denn-gubsky/loomcycle/internal/keyrotation/keyrotationtest"
)

// The whole of an operator's rotation of the sealed stores: plan, write,
// check, and start with the new key alone.
func TestSecretsReseal_FinishesARotationWithTheServersKeyID(t *testing.T) {
	a, b := keyrotationtest.Key('a'), keyrotationtest.Key('b')
	st, cfgPath := secretsCmdEnv(t, b, a)
	rows := keyrotationtest.Fill(t, st, a, "old")
	keys := keyrotationtest.Keys(t, b, a)

	code, out, errOut := runSecretsForTest("reseal", "--config", cfgPath)
	if code != 0 || !strings.Contains(out, "Dry run: nothing is written.") || !strings.Contains(out, "credentials: 5 would move to key "+keys.CurrentID()) ||
		!strings.Contains(out, "Sealed values are left. Run `loomcycle secrets reseal`.") {
		t.Fatalf("dry run: exit %d %s\n%s", code, errOut, out)
	}
	wantNoneOf(t, "the dry run", out+errOut, rows.Private(a, b))
	keyrotationtest.Opens(t, st, a, rows)

	// The id of any other key, the previous one and an empty one included,
	// writes nothing.
	for _, id := range []string{keys.PreviousID(), "", "0000000000000000", b} {
		code, out, errOut := runSecretsForTest("reseal", "--config", cfgPath, "--server-key", id)
		if code != 2 || !strings.Contains(errOut, "refused: --server-key") {
			t.Errorf("--server-key of another key: exit %d (%s), want 2", code, errOut)
		}
		// The right id is not given away: it must come from the server.
		if strings.Contains(out+errOut, keys.CurrentID()) {
			t.Errorf("the refusal gives the id it asked for: %s", errOut)
		}
		wantNoneOf(t, "the refusal", out+errOut, []string{a, b}) // b: the key pasted for its id
	}
	keyrotationtest.Opens(t, st, a, rows)

	code, out, errOut = runSecretsForTest("reseal", "--config", cfgPath, "--server-key", keys.CurrentID())
	if code != 0 || !strings.Contains(out, "credentials: 5 moved to key "+keys.CurrentID()) || strings.Contains(out, "Sealed values are left") ||
		!strings.Contains(out, "The audit chain still needs the previous key. This release cannot move the chain") {
		t.Fatalf("reseal: exit %d %s\n%s", code, errOut, out)
	}
	wantNoneOf(t, "the output", out+errOut, rows.Private(a, b))
	keyrotationtest.Opens(t, st, b, rows)

	code, out, errOut = runSecretsForTest("reseal", "--config", cfgPath, "--server-key", keys.CurrentID(), "--json")
	var again struct {
		DryRun bool                   `json:"dry_run"`
		Reseal []keyrotation.Resealed `json:"reseal"`
		Status keyrotation.Status     `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &again); code != 0 || err != nil || again.DryRun || len(again.Reseal) != 4 || again.Status.CurrentKey != keys.CurrentID() {
		t.Fatalf("second run: exit %d err=%v %s\n%s", code, err, errOut, out)
	}
	for _, r := range again.Reseal {
		if r.Moved != 0 {
			t.Errorf("the second run moved %d rows of %s", r.Moved, r.Store)
		}
	}
	wantNoneOf(t, "--json", out+errOut, rows.Private(a, b))

	// The new key alone: no sealed row is under a key it does not know.
	t.Setenv("LOOMCYCLE_SECRET_KEY_PREVIOUS", "")
	_, out, _ = runSecretsForTest("status", "--config", cfgPath, "--json")
	var s keyrotation.Status
	if err := json.Unmarshal([]byte(out), &s); err != nil || s.SealedRows(keyrotation.ClassOther) != 0 || s.SealedRows(keyrotation.ClassCurrent) != 9 {
		t.Fatalf("with the new key alone: err=%v\n%s", err, out)
	}
}

func TestSecretsReseal_RefusesKeysThatCannotBeTheServers(t *testing.T) {
	a, b, c := keyrotationtest.Key('a'), keyrotationtest.Key('b'), keyrotationtest.Key('c')
	st, cfgPath := secretsCmdEnv(t, b, "")
	rows := keyrotationtest.Fill(t, st, a, "old")
	for _, tc := range []struct{ current, previous, want string }{
		{b, "", "LOOMCYCLE_SECRET_KEY_PREVIOUS is not set"},
		{b, c, "neither LOOMCYCLE_SECRET_KEY nor LOOMCYCLE_SECRET_KEY_PREVIOUS"},
	} {
		t.Setenv("LOOMCYCLE_SECRET_KEY", tc.current)
		t.Setenv("LOOMCYCLE_SECRET_KEY_PREVIOUS", tc.previous)
		for _, args := range [][]string{nil, {"--server-key", keyrotationtest.Keys(t, tc.current, tc.previous).CurrentID()}} {
			code, out, errOut := runSecretsForTest(append([]string{"reseal", "--config", cfgPath}, args...)...)
			if code != 2 || !strings.Contains(errOut, tc.want) || out != "" {
				t.Errorf("reseal %v: exit %d (%s), want a refusal saying %q", args, code, errOut, tc.want)
			}
			wantNoneOf(t, "the refusal", errOut, rows.Private(a, b, c))
		}
	}
	keyrotationtest.Opens(t, st, a, rows)
}

func TestSecretsReseal_ReportsARowThatDoesNotOpenAndExitsOne(t *testing.T) {
	a, b := keyrotationtest.Key('a'), keyrotationtest.Key('b')
	st, cfgPath := secretsCmdEnv(t, b, a)
	rows := keyrotationtest.Fill(t, st, a, "old")
	keyrotationtest.Damage(t, st, rows.Plain)
	code, out, errOut := runSecretsForTest("reseal", "--config", cfgPath, "--server-key", keyrotationtest.Keys(t, b, a).CurrentID())
	if code != 1 || !strings.Contains(out, "credentials: 4 moved to key") || !strings.Contains(out, "1 do not open") || !strings.Contains(out, "Sealed values are left.") {
		t.Fatalf("exit %d %s\n%s", code, errOut, out)
	}
	wantNoneOf(t, "the output", out+errOut, rows.Private(a, b))
}

// Deleting a Crypto key destroys the only thing that can decrypt what it
// encrypted, so the report must never send an operator there.
func TestSecretsReseal_NamesACryptoVersionThatDoesNotOpenAndNeverAdvisesDeletingTheKey(t *testing.T) {
	report := func(v keyrotation.UnopenedVersion, unopened int64) string {
		var b strings.Builder
		printResealed(&b, []keyrotation.Resealed{{Store: keyrotation.StoreCredentials, Unopened: unopened, Versions: []keyrotation.UnopenedVersion{v}}}, true, "k")
		return b.String()
	}
	v := keyrotation.UnopenedVersion{Tenant: "acme", Scope: "tenant", Name: "fields\x1b", Version: 3}
	used := report(v, 1)
	v.Retired = true
	retired := report(v, 0)
	for _, tc := range []struct {
		out  string
		want []string
	}{
		{used, []string{`Crypto key "fields\x1b" (tenant "acme"`, "version 3 does not open (in use)", "Do not delete the key", "op=set_min_version"}},
		{retired, []string{"version 3 does not open (retired)", "op=delete_version", "no reason to delete the key"}},
	} {
		for _, w := range tc.want {
			if !strings.Contains(tc.out, w) {
				t.Errorf("the report lacks %q:\n%s", w, tc.out)
			}
		}
		if strings.Contains(tc.out, "or delete it") || strings.Contains(tc.out, "\x1b") {
			t.Errorf("the report advises a delete or prints a raw escape:\n%s", tc.out)
		}
	}
}
