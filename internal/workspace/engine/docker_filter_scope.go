package engine

import "path/filepath"

// DockerFilterScope is what a docker filter in front of a worker's daemon
// holds that worker to (RFC HJ §2, D1). It is derived from the same
// ContainerOptions the worker runs with, so the filter cannot drift from the
// engine: the images a create may name, the one user a session runs as, the
// runtime, and the directories a bind may come from, as the daemon sees them.
type DockerFilterScope struct {
	// WorkerKey is the worker's key (WorkerKey(id, root)): the value of
	// LabelWorker on its objects and part of their names.
	WorkerKey string
	// Images are the session image and, when it differs, the gateway's.
	Images []string
	// User is the uid:gid a session and a gateway run as.
	User string
	// Runtime is the OCI runtime every create names; "" is the daemon's
	// default.
	Runtime string
	// BindRoots are where every bind source of the engine lies, as the daemon
	// sees them: the worker's root (sessions and git mirrors) and this
	// worker's egress directory (the gateway's socket directories, the
	// forwarder and cargo's config).
	BindRoots []string
}

// DockerFilterScope derives the scope from o, whose WorkerKey and User the
// caller has set as the worker sets them. root is the worker's root as the
// worker sees it (LOOMCYCLE_WORKSPACE_ROOT), already absolute.
func (o ContainerOptions) DockerFilterScope(root string) DockerFilterScope {
	s := DockerFilterScope{WorkerKey: o.WorkerKey, Images: []string{o.Image}, User: o.User, Runtime: o.Runtime}
	hostRoot := root
	if o.HostRoot != "" {
		hostRoot = o.HostRoot
	}
	s.BindRoots = []string{filepath.Clean(hostRoot)}
	if o.Egress != nil {
		if o.Egress.Image != "" && o.Egress.Image != o.Image {
			s.Images = append(s.Images, o.Egress.Image)
		}
		dir := o.Egress.HostDir
		if dir == "" {
			dir = o.Egress.Dir
		}
		s.BindRoots = append(s.BindRoots, filepath.Join(dir, o.WorkerKey))
	}
	return s
}
