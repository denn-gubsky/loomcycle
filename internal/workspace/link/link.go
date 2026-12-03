// Package link carries loomlink, the command a linked workspace's
// processes reach their link with (RFC HL §3, plan B13): one python3 file,
// embedded here so a host worker can write it into its own root and a
// session image can copy it (Dockerfile.workspace), as the kernel drivers
// are carried.
package link

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
)

// Command is loomlink's name on a linked process's PATH.
const Command = "loomlink"

// ImageBinDir is where the workspace session image carries loomlink, first
// on the image's PATH (Dockerfile.workspace).
const ImageBinDir = "/opt/loomcycle/bin"

//go:embed loomlink
var source []byte

// Source is loomlink's text.
func Source() []byte { return bytes.Clone(source) }

// Write writes loomlink into dir/<digest>/bin/ and returns that folder, the
// one a host engine's linked process gets first on its PATH. The folder is
// named by loomlink's digest, so a worker of another build never runs this
// build's copy, and a copy someone changed is written again. Owner-only:
// the host engine runs a workspace's processes as the worker's own user.
func Write(dir string) (string, error) {
	sum := sha256.Sum256(source)
	bin := filepath.Join(dir, hex.EncodeToString(sum[:])[:16], "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		return "", fmt.Errorf("making loomlink's folder: %w", err)
	}
	path := filepath.Join(bin, Command)
	// #nosec G304 -- path is the worker's own folder joined with a fixed name, never input from an op
	if b, err := os.ReadFile(path); err == nil && bytes.Equal(b, source) {
		if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0o100 != 0 {
			return bin, nil
		}
	}
	tmp := path + ".tmp"
	// #nosec G306 -- a program the worker's own user runs: owner-only, executable
	if err := os.WriteFile(tmp, source, 0o700); err != nil {
		return "", fmt.Errorf("writing loomlink: %w", err)
	}
	// #nosec G302 -- a program the worker's own user runs: owner-only, executable
	if err := os.Chmod(tmp, 0o700); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("writing loomlink: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("placing loomlink: %w", err)
	}
	return bin, nil
}
