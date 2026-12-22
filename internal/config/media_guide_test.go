package config

import (
	"os"
	"regexp"
	"testing"
)

// The example an operator copies from the guide has to load.
func TestMedia_TheGuidesExampleLoads(t *testing.T) {
	guide, err := os.ReadFile("../../docs/MEDIA.md")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)```yaml\n(.*?)```").FindSubmatch(guide)
	if m == nil {
		t.Fatal("the guide has no example")
	}
	cfg, err := loadMediaRaw(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(cfg.Media.Profiles); n != 2 {
		t.Errorf("%d profiles", n)
	}
}
