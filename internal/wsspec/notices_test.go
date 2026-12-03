package wsspec

import "testing"

func TestValidServerName_AcceptsOnlyAWorkersServerName(t *testing.T) {
	for s, want := range map[string]bool{
		"srv-1":          true,
		"srv-42":         true,
		"srv-4294967295": true,
		"srv-4294967296": false,
		"srv-0":          false,
		"srv-01":         false,
		"srv-":           false,
		"srv--1":         false,
		"srv-1a":         false,
		"srv-+1":         false,
		"SRV-1":          false,
		"1":              false,
		"":               false,
		"srv-1\n":        false,
	} {
		if got := ValidServerName(s); got != want {
			t.Errorf("ValidServerName(%q) = %v, want %v", s, got, want)
		}
	}
}
