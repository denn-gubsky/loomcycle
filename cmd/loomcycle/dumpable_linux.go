//go:build linux

package main

import "golang.org/x/sys/unix"

// markNonDumpable makes the core's /proc/<pid> files (environ, mem, maps)
// unreadable to other processes of the same uid and stops them attaching to
// it (D-N4). A stdio MCP server, a conversion helper or a local workspace
// command runs as the core's own user; without this, any of them could read
// every secret in the core's environment from /proc/<core>/environ. A child
// that execs is dumpable again, so this changes nothing for the children
// themselves. It also turns off core dumps of the core, and a debugger must
// run as root to attach.
func markNonDumpable() error {
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}
