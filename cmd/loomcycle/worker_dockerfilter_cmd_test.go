package main

import (
	"bytes"
	"strings"
	"testing"
)

// The docker filter refuses to start on what would leave it enforcing the
// wrong worker's scope: no --id (its key could not match the worker's), no
// root, a session user of root, or an image the engine itself refuses.
func TestDockerFilterCmd_RefusesToStartWithoutTheWorkersScope(t *testing.T) {
	root := t.TempDir()
	for name, c := range map[string]struct {
		args []string
		env  map[string]string
		want string
	}{
		"no id":         {[]string{"--role", "docker-filter"}, map[string]string{"LOOMCYCLE_WORKSPACE_ROOT": root, "LOOMCYCLE_WORKSPACE_CONTAINER_IMAGE": "i:1"}, "needs --id"},
		"no root":       {[]string{"--role", "docker-filter", "--id", "w"}, map[string]string{"LOOMCYCLE_WORKSPACE_ROOT": "", "LOOMCYCLE_WORKSPACE_CONTAINER_IMAGE": "i:1"}, "LOOMCYCLE_WORKSPACE_ROOT"},
		"no image":      {[]string{"--role", "docker-filter", "--id", "w"}, map[string]string{"LOOMCYCLE_WORKSPACE_ROOT": root, "LOOMCYCLE_WORKSPACE_CONTAINER_IMAGE": ""}, "image"},
		"a root user":   {[]string{"--role", "docker-filter", "--id", "w"}, map[string]string{"LOOMCYCLE_WORKSPACE_ROOT": root, "LOOMCYCLE_WORKSPACE_CONTAINER_IMAGE": "i:1", "LOOMCYCLE_DOCKER_FILTER_SESSION_USER": "0:0"}, "root"},
		"a bad runtime": {[]string{"--role", "docker-filter", "--id", "w"}, map[string]string{"LOOMCYCLE_WORKSPACE_ROOT": root, "LOOMCYCLE_WORKSPACE_CONTAINER_IMAGE": "i:1", "LOOMCYCLE_WORKSPACE_CONTAINER_RUNTIME": "/usr/bin/runc"}, "runtime"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, k := range []string{"LOOMCYCLE_DOCKER_FILTER_SESSION_USER", "LOOMCYCLE_WORKSPACE_CONTAINER_RUNTIME"} {
				t.Setenv(k, "")
			}
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			var stderr bytes.Buffer
			if code := runWorker(c.args, &stderr); code != 2 || !strings.Contains(stderr.String(), c.want) {
				t.Errorf("%d %q, want 2 naming %q", code, stderr.String(), c.want)
			}
		})
	}
}
