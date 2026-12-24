package shell

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// The name carries the file's hash, as a browser keeps it for a year, and
// the page asks for the same name.
func TestLottie_TheNameIsTheFiles(t *testing.T) {
	b, ct, ok := Lottie(LottiePlayer)
	if !ok || !strings.HasPrefix(ct, "text/javascript") {
		t.Fatalf("no player: %v %q", ok, ct)
	}
	sum := sha256.Sum256(b)
	if want := "lottie_light-5.13.0." + hex.EncodeToString(sum[:])[:12] + ".js"; LottiePlayer != want {
		t.Errorf("it is named %s, want %s", LottiePlayer, want)
	}
	js, _, _ := Asset("/shell.js")
	if !strings.Contains(string(js), `"`+LottiePlayer+`"`) {
		t.Error("shell.js names another file")
	}
	for _, no := range []string{"eval(", "new Function"} {
		if strings.Contains(string(b), no) {
			t.Errorf("the player holds %q", no)
		}
	}
	if _, _, ok := Lottie("LICENSE.md"); !ok {
		t.Error("no licence")
	}
	if _, _, ok := Lottie("README.md"); ok {
		t.Error("any file of the directory is served")
	}
}
