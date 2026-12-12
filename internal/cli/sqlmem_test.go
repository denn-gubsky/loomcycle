package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

func TestRunSqlmem_UnknownVerbAndMissingDSNAreRefused(t *testing.T) {
	t.Setenv("LOOMCYCLE_SQLMEM_PG_DSN", "")
	var out, errb bytes.Buffer
	if code := RunSqlmem([]string{"rename-all"}, "", &out, &errb); code == 0 {
		t.Errorf("unknown verb exited 0")
	}
	errb.Reset()
	if code := RunSqlmem([]string{"migrate-names"}, "", &out, &errb); code == 0 || !strings.Contains(errb.String(), "LOOMCYCLE_SQLMEM_PG_DSN") {
		t.Errorf("no DSN: exit %d, stderr %q; want a refusal naming where a DSN comes from", code, errb.String())
	}
	errb.Reset()
	if code := RunSqlmem(nil, "", &out, &errb); code != 2 || !strings.Contains(errb.String(), "migrate-names") {
		t.Errorf("no verb: exit %d, stderr %q; want the usage", code, errb.String())
	}
}

// TestRunSqlmem_FailureNeverPrintsTheDSNPassword: a connection that fails
// reports the failure without the admin password.
func TestRunSqlmem_FailureNeverPrintsTheDSNPassword(t *testing.T) {
	const pw = "do-not-print-this-pw"
	var out, errb bytes.Buffer
	code := RunSqlmem([]string{"migrate-names", "--dsn", "postgres://admin:" + pw + "@127.0.0.1:1/none?connect_timeout=1"}, "", &out, &errb)
	if code == 0 {
		t.Fatalf("unreachable database exited 0")
	}
	if strings.Contains(out.String()+errb.String(), pw) {
		t.Errorf("the output carries the DSN password")
	}
}

func TestPrintNamesReport_ListsMovedSkippedAndUnregistered(t *testing.T) {
	var out bytes.Buffer
	printNamesReport(&out, &sqlmem.NamesReport{
		FromVersion: 1, ToVersion: 2,
		Moved:        []sqlmem.ScopeNames{{Tenant: "t", Scope: "agent", ScopeID: "a", From: "sqlmem_s_x", To: "sqlmem_s2_y"}},
		Skipped:      []sqlmem.ScopeNames{{Tenant: "t", Scope: "user", ScopeID: "u", From: "sqlmem_s_z", Reason: "shared"}},
		Unregistered: []string{"sqlmem_s_old"},
		AlreadyDone:  2,
	})
	for _, want := range []string{"names version 1 -> 2", "moved    t/agent/a: sqlmem_s_x -> sqlmem_s2_y", "SKIPPED  t/user/u (sqlmem_s_z): shared", "already under the new names: 2", "sqlmem_s_old"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}
}
