package config

import (
	"strings"
	"testing"
	"time"
)

// RFC HW §3.4: storage.deleted_retention_days is how long a deleted document or
// chunk stays restorable before the sweep removes it. Default 30; 1 to 365; any
// other value refused at load.
func TestDeletedRetention_DefaultsToThirtyDays(t *testing.T) {
	cfg, err := loadYAMLString(t, "defaults: {provider: mock}\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Storage.DeletedRetention(); got != 30*24*time.Hour {
		t.Errorf("DeletedRetention() = %v, want 30 days", got)
	}
}

func TestDeletedRetention_TakesAValueInRange(t *testing.T) {
	for _, days := range []string{"1", "7", "365"} {
		cfg, err := loadYAMLString(t, "defaults: {provider: mock}\nstorage:\n  deleted_retention_days: "+days+"\n")
		if err != nil {
			t.Fatalf("%s: %v", days, err)
		}
		want := map[string]time.Duration{"1": 24 * time.Hour, "7": 7 * 24 * time.Hour, "365": 365 * 24 * time.Hour}[days]
		if got := cfg.Storage.DeletedRetention(); got != want {
			t.Errorf("%s: DeletedRetention() = %v, want %v", days, got, want)
		}
	}
}

func TestDeletedRetention_RefusesAValueOutsideOneTo365AtLoad(t *testing.T) {
	for _, days := range []string{"0", "-1", "366"} {
		_, err := loadYAMLString(t, "defaults: {provider: mock}\nstorage:\n  deleted_retention_days: "+days+"\n")
		if err == nil || !strings.Contains(err.Error(), "storage.deleted_retention_days") {
			t.Errorf("deleted_retention_days: %s loaded (err %v), want a refusal naming the key", days, err)
		}
	}
}
