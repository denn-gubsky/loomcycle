package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// noLinkBelow refuses a bind source p, as the worker sees it, that is not
// below base or that has a symbolic link (or nothing) at any component below
// base (RFC HJ D3). The worker owns the directories it binds, so a process
// running as the worker could plant `workspaces/x -> /` there, and the daemon
// would mount what the link names. Each component is read with Lstat, which
// never follows it.
//
// Checked right before the run that binds p. A link swapped in between this
// check and the daemon's mount is the residual the RFC documents; a docker
// filter checks again at create and at start.
func noLinkBelow(base, p string) error {
	rel, err := filepath.Rel(base, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("the bind source %q is not below %q", p, base)
	}
	cur := base
	for _, el := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, el)
		fi, err := os.Lstat(cur)
		if err != nil {
			return fmt.Errorf("the bind source %q: %w", p, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("the bind source %q holds a link at %q; refusing to mount it", p, cur)
		}
	}
	return nil
}

// RawDockerSocket reports whether a docker CLI with DOCKER_HOST set to host
// may talk to the daemon's own socket (unset is the default unix socket), which
// is as good as root on the daemon's host (RFC HJ §1, D4). A worker on the
// container engine should talk to the docker filter instead; a unix socket
// may be the filter's own, which only asking the socket tells apart.
func RawDockerSocket(host string) bool {
	host = strings.TrimSpace(host)
	return host == "" || strings.HasPrefix(host, "unix://")
}
