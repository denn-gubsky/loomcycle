package docversion

import (
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// cloudComposeService is the part of a compose service the docker-filter
// checks read.
type cloudComposeService struct {
	Command     []string          `yaml:"command"`
	Environment map[string]string `yaml:"environment"`
	Volumes     []string          `yaml:"volumes"`
}

// namedVolumeMount splits a short-syntax volume entry into a named volume
// and its target; ok is false for a bind mount (a source that is a path or a
// ${VAR} that names one).
func namedVolumeMount(v string) (name, target string, ok bool) {
	parts := strings.Split(v, ":")
	if len(parts) < 2 {
		return "", "", false
	}
	src := parts[0]
	if src == "" || strings.ContainsAny(src, "/$.~") {
		return "", "", false
	}
	return src, parts[1], true
}

// TestCloudCompose_DockerFilterListensOnASocketOnlyTheWorkerMounts: the
// cloud workspace worker and its docker filter share the runtime's network
// namespace with the runtime, the conversion workers and tailscale, so a TCP
// listener there (even on the loopback) is reachable by every one of them,
// and only the filter's scope check stands between them and the host's
// Docker. The filter must listen on a unix socket in a named volume that the
// filter and the workspace worker alone mount, and the worker must dial it.
func TestCloudCompose_DockerFilterListensOnASocketOnlyTheWorkerMounts(t *testing.T) {
	f := filepath.Join("..", "..", "..", "cloud-deployment", "docker-compose.yaml")
	raw, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]cloudComposeService `yaml:"services"`
		Volumes  map[string]any                 `yaml:"volumes"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s: %v", f, err)
	}
	filter, ok := doc.Services["docker-filter"]
	if !ok || !strings.Contains(strings.Join(filter.Command, " "), "--role docker-filter") {
		t.Fatalf("%s: no docker-filter service running --role docker-filter", f)
	}
	worker, ok := doc.Services["workspace-worker"]
	if !ok {
		t.Fatalf("%s: no workspace-worker service", f)
	}

	listen := filter.Environment["LOOMCYCLE_DOCKER_FILTER_LISTEN"]
	sock, isUnix := strings.CutPrefix(listen, "unix://")
	if !isUnix || !path.IsAbs(sock) {
		t.Fatalf("docker-filter listens on %q: want unix:///<path> (a TCP port in the shared netns is reachable by every container in it)", listen)
	}
	if got := worker.Environment["DOCKER_HOST"]; got != listen {
		t.Errorf("workspace-worker DOCKER_HOST = %q, want the filter's socket %q", got, listen)
	}

	// The volume that holds the socket: the filter's named volume at the
	// socket's directory.
	dir := path.Dir(sock)
	vol := ""
	for _, v := range filter.Volumes {
		if name, target, ok := namedVolumeMount(v); ok && path.Clean(target) == dir {
			vol = name
		}
	}
	if vol == "" {
		t.Fatalf("docker-filter mounts no named volume at %s, the directory of its socket", dir)
	}
	if _, ok := doc.Volumes[vol]; !ok {
		t.Errorf("volume %q is not declared under the top-level volumes:", vol)
	}
	for name, svc := range doc.Services {
		for _, v := range svc.Volumes {
			n, target, ok := namedVolumeMount(v)
			if !ok || n != vol {
				continue
			}
			switch name {
			case "docker-filter":
			case "workspace-worker":
				if path.Clean(target) != dir {
					t.Errorf("workspace-worker mounts %q at %s, want %s (where DOCKER_HOST points)", vol, target, dir)
				}
			default:
				t.Errorf("service %q mounts the docker filter's socket volume %q: only docker-filter and workspace-worker may", name, vol)
			}
		}
	}
	mounted := false
	for _, v := range worker.Volumes {
		if n, _, ok := namedVolumeMount(v); ok && n == vol {
			mounted = true
		}
	}
	if !mounted {
		t.Errorf("workspace-worker does not mount %q, so it cannot reach the filter's socket", vol)
	}
}
