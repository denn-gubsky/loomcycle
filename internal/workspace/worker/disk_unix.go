//go:build darwin || linux

package worker

import "golang.org/x/sys/unix"

// freeDisk is the bytes an unprivileged process may still write on dir's
// file system; ok is false when it cannot be read.
func freeDisk(dir string) (n int64, ok bool) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, false
	}
	return int64(st.Bavail) * int64(st.Bsize), true
}
