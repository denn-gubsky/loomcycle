package config

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The examples an operator copies from the guide have to load, and to give runs
// the inbox the tool needs. The directory they name is the operator's to make.
func TestMedia_TheGuidesExampleLoads(t *testing.T) {
	const dir = "/srv/loomcycle/dynamic"
	for _, page := range []string{"../../docs/MEDIA.md", "../../docs/configuration/generated-media.md"} {
		guide, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile("(?s)```yaml\n(.*?)```").FindSubmatch(guide)
		if m == nil {
			t.Fatalf("%s has no example", page)
		}
		cfg, err := loadMediaRaw(strings.Replace(string(m[1]), dir, t.TempDir(), 1))
		if err != nil {
			t.Fatalf("%s: %v", page, err)
		}
		if n := len(cfg.Media.Profiles); n != 2 {
			t.Errorf("%s: %d profiles", page, n)
		}
		if len(cfg.Warnings) != 0 {
			t.Errorf("%s loads with warnings: %v", page, cfg.Warnings)
		}
	}
}
