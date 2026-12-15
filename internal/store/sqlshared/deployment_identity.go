package sqlshared

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IF Q3a: the deployment id, one row every replica shares. Its hash
// labels the shared tenant "" in the git commit author's fallback address,
// so two single-tenant deployments on one forge never share an address.

// DeploymentIDGetOrCreate returns the stored deployment id, first storing a
// new random one when there is none. Replicas booting at once each try to
// insert their own and keep whichever row landed: the insert does nothing on
// a conflict, and the read that follows returns the one stored id.
func DeploymentIDGetOrCreate(ctx context.Context, db DB) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("deployment_identity: generating an id: %w", err)
	}
	d := db.Dialect()
	if _, err := db.Exec(ctx, `INSERT INTO deployment_identity (singleton, deployment_id, created_at)
		VALUES (1, ?, ?) ON CONFLICT (singleton) DO NOTHING`, hex.EncodeToString(b[:]), d.TimeArg(time.Now().UTC())); err != nil {
		return "", fmt.Errorf("deployment_identity insert: %w", err)
	}
	return DeploymentIDGet(ctx, db)
}

// DeploymentIDGet returns the stored deployment id; ErrNotFound when none
// was stored yet. It never writes, so a snapshot capture can call it.
func DeploymentIDGet(ctx context.Context, db DB) (string, error) {
	var id string
	err := db.QueryRow(ctx, `SELECT deployment_id FROM deployment_identity WHERE singleton = 1`).Scan(&id)
	if IsNoRows(err) {
		return "", &store.ErrNotFound{Kind: "deployment_identity", ID: "deployment"}
	}
	if err != nil {
		return "", fmt.Errorf("deployment_identity read: %w", err)
	}
	return id, nil
}

// DeploymentIDSet stores id as the deployment id, replacing the one there:
// a snapshot restore adopts the source's id (RFC IF Q3b).
func DeploymentIDSet(ctx context.Context, db DB, id string) error {
	if !store.ValidDeploymentID(id) {
		return fmt.Errorf("deployment_identity: %q is not 32 lower-case hex digits", id)
	}
	d := db.Dialect()
	if _, err := db.Exec(ctx, `INSERT INTO deployment_identity (singleton, deployment_id, created_at)
		VALUES (1, ?, ?) ON CONFLICT (singleton) DO UPDATE SET deployment_id = excluded.deployment_id`,
		id, d.TimeArg(time.Now().UTC())); err != nil {
		return fmt.Errorf("deployment_identity set: %w", err)
	}
	return nil
}
