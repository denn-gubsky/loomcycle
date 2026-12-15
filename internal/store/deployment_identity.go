package store

import "context"

// DeploymentStore keeps the deployment id (RFC IF Q3a): a random 128-bit
// value, 32 lower-case hex digits, stored once in one row every replica
// shares. The git commit author's fallback address labels the shared tenant
// "" by its hash.
type DeploymentStore interface {
	// DeploymentIDGetOrCreate returns the stored id, storing a new random
	// one first when there is none. Safe for replicas booting at once:
	// every caller gets the one id that landed.
	DeploymentIDGetOrCreate(ctx context.Context) (string, error)
	// DeploymentIDGet returns the stored id; ErrNotFound when none is
	// stored. It never writes.
	DeploymentIDGet(ctx context.Context) (string, error)
	// DeploymentIDSet replaces the stored id (a snapshot restore adopts the
	// source's). An id that is not ValidDeploymentID is refused.
	DeploymentIDSet(ctx context.Context, id string) error
}

// ValidDeploymentID reports whether id has the deployment id's shape: 32
// lower-case hex digits.
func ValidDeploymentID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
