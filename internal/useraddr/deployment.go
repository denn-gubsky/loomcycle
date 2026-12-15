package useraddr

import (
	"crypto/sha256"
	"encoding/hex"
	"sync/atomic"
)

// DeploymentIDLabel is the label a stored deployment id gives the shared
// tenant "" (RFC IF Q3a): the first 8 hex digits of SHA-256 of the id.
func DeploymentIDLabel(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:4])
}

// DeploymentLabel holds the shared tenant's label derived from the stored
// deployment id. Boot sets it once the store is open; a snapshot restore
// that adopts the source's id sets it again, so this replica names commits
// by the adopted label at once. It is shared by pointer between the Git and
// Workspace tools, Context op=self and the HTTP server, which must all
// compute the address a commit uses. A nil holder, or one never set, reads
// "".
type DeploymentLabel struct {
	label atomic.Pointer[string]
}

// SetID derives the label from the deployment id and holds it.
func (d *DeploymentLabel) SetID(id string) {
	l := DeploymentIDLabel(id)
	d.label.Store(&l)
}

// Get is the held label, "" when none is held.
func (d *DeploymentLabel) Get() string {
	if d == nil {
		return ""
	}
	if l := d.label.Load(); l != nil {
		return *l
	}
	return ""
}

// Resolve is the shared tenant's label under git.author: the operator's
// pin (git.author.deployment_label) when set, else the held label.
func (d *DeploymentLabel) Resolve(pin string) string {
	if pin != "" {
		return pin
	}
	return d.Get()
}
