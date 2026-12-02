package sqlmem

import "testing"

// A missing temp_file_limit grant leaves a scope free to fill the database
// server's disk with spilled sorts, so health reports it, not only a log line.
func TestManager_WarningsNameAMissingTempFileLimitGrant(t *testing.T) {
	b := &postgresBackend{}
	if w := (&Manager{managerCore: &managerCore{backend: b}}).Warnings(); len(w) != 0 {
		t.Fatalf("warnings with the grant not refused = %v, want none", w)
	}
	b.tempLimitMissing.Store(true)
	w := (&Manager{managerCore: &managerCore{backend: b}}).Warnings()
	if len(w) != 1 || w[0] != tempFileLimitWarning {
		t.Fatalf("warnings = %v, want the temp_file_limit warning", w)
	}
}

func TestManager_WarningsAreNoneOnSQLite(t *testing.T) {
	if w := newTestManager(t, Config{}).Warnings(); len(w) != 0 {
		t.Errorf("sqlite warnings = %v, want none", w)
	}
}
