package archtest

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestModelConfig_IsReadThroughTheTenantsConfiguration holds that no run path
// reads aliases, tiers, user tiers, order, defaults or prices from the
// operator's config directly.
func TestModelConfig_IsReadThroughTheTenantsConfiguration(t *testing.T) {
	root := moduleRoot(t)
	found := map[string][]int{}
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			// The config package owns the fields, modelconfig merges them, and
			// the CLI reads a file on its own machine, for no tenant.
			for _, p := range []string{"internal/config/", "internal/modelconfig/", "internal/cli/"} {
				if strings.HasPrefix(rel, p) {
					return nil
				}
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			lines, err := modelConfigReads(rel, src)
			if len(lines) > 0 {
				found[rel] = lines
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range checkModelConfigReads(found) {
		t.Error(p)
	}
}

// TestModelConfig_ReportsARead shows the rule can fail, and what it lets be.
func TestModelConfig_ReportsARead(t *testing.T) {
	src := `package x
func a(s *S) { _ = s.cfg().Tiers }
func b(s *S) { c := s.cfg(); _ = c.Models["x"]; c = other(); _ = c.Models }
func d(cfg *Config) { _ = cfg.Pricing; _ = cfg.Defaults.Model; _, _, _, _ = cfg.ResolveAgentDefModel("a", d) }
func e(t *Tool) { _ = t.Cfg.UserTiers }
func ok(s *S) { m := s.tenantModels(); _ = m.Config.Tiers; cfg := m.Config; _ = cfg.Models; _ = s.cfg().Env; _ = resp.Models }
`
	lines, err := modelConfigReads("x.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{2, 3, 4, 4, 4, 5}; !slices.Equal(lines, want) {
		t.Errorf("reads at lines %v, want %v", lines, want)
	}
	found := map[string][]int{"internal/api/http/new.go": {7}}
	for file, ex := range modelConfigExempt {
		found[file] = make([]int, ex.n)
	}
	if got := checkModelConfigReads(found); len(got) != 1 || !strings.Contains(got[0], "new.go: 1 reads") {
		t.Errorf("a new read: %v", got)
	}
	delete(found, "internal/api/http/new.go")
	delete(found, "internal/api/http/throughput.go")
	if got := checkModelConfigReads(found); len(got) != 1 || !strings.Contains(got[0], "lower its entry") {
		t.Errorf("a stale exemption: %v", got)
	}
}
