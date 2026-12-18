package jsonkey

import (
	"encoding/json"
	"testing"
)

// TestFold_EqualExactlyWhenTheDecoderMatches: two keys fold alike exactly when
// encoding/json fills the same field from both.
func TestFold_EqualExactlyWhenTheDecoderMatches(t *testing.T) {
	kelvin, longS := string(rune(0x212A)), string(rune(0x017F))
	type target struct {
		Key    string `json:"key"`
		Status string `json:"status"`
		Bearer string `json:"user_bearer"`
	}
	for _, k := range []string{
		"key", "KEY", "Key", kelvin + "ey", "keys", "ke",
		"status", "STATUS", longS + "tatus", "statu",
		"user_bearer", "USER_BEARER", "User_Bearer", "userbearer", "user-bearer",
	} {
		raw, _ := json.Marshal(map[string]string{k: "v"})
		var got target
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		for name, filled := range map[string]bool{"key": got.Key != "", "status": got.Status != "", "user_bearer": got.Bearer != ""} {
			if (Fold(k) == name) != filled {
				t.Errorf("Fold(%q) = %q; the decoder filled %q: %v", k, Fold(k), name, filled)
			}
		}
	}
}
