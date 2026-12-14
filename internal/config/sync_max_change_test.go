package config

import (
	"strings"
	"testing"
)

// RFC IC P3: storage.sync_max_change_percent is the document sync mass-change
// guard's share. Default 30; 1 to 100; any other value refused at load.
func TestSyncMaxChangePercent_DefaultsToThirtyAndTakesAValueInRange(t *testing.T) {
	cfg, err := loadYAMLString(t, "defaults: {provider: mock}\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Storage.SyncMaxChangePercent(); got != 30 {
		t.Errorf("default = %d, want 30", got)
	}
	cfg, err = loadYAMLString(t, "defaults: {provider: mock}\nstorage:\n  sync_max_change_percent: 100\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Storage.SyncMaxChangePercent(); got != 100 {
		t.Errorf("set = %d, want 100", got)
	}
}

func TestSyncMaxChangePercent_RefusesAValueOutsideOneTo100AtLoad(t *testing.T) {
	for _, pct := range []string{"0", "-5", "101"} {
		_, err := loadYAMLString(t, "defaults: {provider: mock}\nstorage:\n  sync_max_change_percent: "+pct+"\n")
		if err == nil || !strings.Contains(err.Error(), "storage.sync_max_change_percent") {
			t.Errorf("sync_max_change_percent: %s loaded (err %v), want a refusal naming the key", pct, err)
		}
	}
}
