package config

import "testing"

// RFC IC P3: storage.sync_max_change_percent is the document sync mass-change
// guard's share. Default 30; 1 to 100.
func TestSyncMaxChangePercent(t *testing.T) {
	for storage, want := range map[string]int{"": 30, "storage: { sync_max_change_percent: 1 }": 1, "storage: { sync_max_change_percent: 100 }": 100} {
		if got := mustLoadYAML(t, yamlDefaults+storage).Storage.SyncMaxChangePercent(); got != want {
			t.Errorf("%q: %d, want %d", storage, got, want)
		}
	}
	for _, pct := range []string{"0", "-5", "101"} {
		t.Run(pct, func(t *testing.T) {
			refuseYAML(t, yamlDefaults+"storage: { sync_max_change_percent: "+pct+" }", "storage.sync_max_change_percent")
		})
	}
}
