package engine

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// RFC HJ D1: what a docker filter derives from the worker's options covers
// exactly what the engine's own run arguments pass: every bind source lies
// under a bind root, every image is one of the scope's, and the user and
// runtime are the scope's. Checked against the arguments the engine builds,
// not a copy of them.
func TestDockerFilterScope_CoversEveryRunTheEngineMakes(t *testing.T) {
	for name, mod := range map[string]func(*ContainerOptions){
		"plain":           nil,
		"host root":       func(o *ContainerOptions) { o.HostRoot = "/host/ws" },
		"egress":          func(o *ContainerOptions) { o.Egress = &ContainerEgress{Dir: "/e"} },
		"egress host dir": func(o *ContainerOptions) { o.Egress = &ContainerEgress{Dir: "/e", HostDir: "/he", Image: "gw:1"} },
		"runtime":         func(o *ContainerOptions) { o.Runtime = "runsc" },
	} {
		c := testContainer(t, mod)
		root := "/w"
		hostDir := filepath.Join(root, "ws1")
		if c.opt.HostRoot != "" {
			hostDir = filepath.Join(c.opt.HostRoot, "ws1")
		}
		mirrorBase := root
		if c.opt.HostRoot != "" {
			mirrorBase = c.opt.HostRoot
		}
		s := c.opt.DockerFilterScope(root)
		runs := [][]string{c.runArgs("ws1", hostDir, filepath.Join(mirrorBase, mirrorsDir, "k", "objects"))}
		if c.egress != nil {
			runs = append(runs, c.gatewayArgs("ws1"))
		}
		probe, err := c.probeArgs()
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, append(probe, c.opt.Image))
		for _, a := range runs {
			for i := 0; i+1 < len(a); i++ {
				switch a[i] {
				case "-v":
					src, _, _ := strings.Cut(a[i+1], ":")
					if !slices.ContainsFunc(s.BindRoots, func(r string) bool { return strings.HasPrefix(src, r+"/") }) {
						t.Errorf("%s: bind %q is under none of %q", name, src, s.BindRoots)
					}
				case "--user":
					if a[i+1] != s.User {
						t.Errorf("%s: user %q, scope %q", name, a[i+1], s.User)
					}
				case "--runtime":
					if a[i+1] != s.Runtime {
						t.Errorf("%s: runtime %q, scope %q", name, a[i+1], s.Runtime)
					}
				case "--label":
					if k, v, _ := strings.Cut(a[i+1], "="); k == LabelWorker && v != s.WorkerKey {
						t.Errorf("%s: worker label %q, scope key %q", name, v, s.WorkerKey)
					}
				case "--name":
					if !strings.HasPrefix(a[i+1], NamePrefix(s.WorkerKey)) {
						t.Errorf("%s: name %q", name, a[i+1])
					}
				}
			}
			if s.Runtime == "" && slices.Contains(a, "--runtime") {
				t.Errorf("%s: a runtime the scope does not name", name)
			}
			if !slices.ContainsFunc(a, func(x string) bool { return slices.Contains(s.Images, x) }) {
				t.Errorf("%s: no scope image %q in %q", name, s.Images, a)
			}
		}
	}
}
