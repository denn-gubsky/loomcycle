package cli

import (
	"os"
	"runtime"
)

// OpenToOthers reports whether path's mode gives its group or other users any
// access (a bit in 0o077), with the permission bits for the message. It is
// false on Windows, where POSIX modes say nothing, and for a missing path.
//
// The data directory (transcripts, token hashes, sealed credentials) and
// auth.env (the bearer) are warned about when open, never changed: a
// directory loomcycle did not create may be a volume other services share.
func OpenToOthers(path string) (perm os.FileMode, open bool, err error) {
	if runtime.GOOS == "windows" {
		return 0, false, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	perm = info.Mode().Perm()
	return perm, perm&0o077 != 0, nil
}
