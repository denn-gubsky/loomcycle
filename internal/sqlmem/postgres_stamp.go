package sqlmem

import (
	"context"
	"fmt"
)

// postgres_stamp.go — which version of the document schema a scope's doc plane
// was last provisioned at (RFC JM §2, Manager.EnsureStamped).
//
// The stamp names the schema by oid as well as by name. A replica of a release
// from before the stamp drops and recreates a scope without touching this table;
// the new schema has another oid, so the old stamp says nothing about it.

// schemaStamped reports whether the scope's doc schema is the one that was
// stamped, at this version, and its tables have left the agent plane. A schema
// that is not there is not stamped, whatever row was left behind.
func (b *postgresBackend) schemaStamped(ctx context.Context, key ScopeKey, stamp string) (bool, error) {
	agentSchema, _, err := b.names.names(key.wholeScope())
	if err != nil {
		return false, err
	}
	docSchema, _, ok := pgDocPair(agentSchema)
	if !ok {
		return false, fmt.Errorf("sqlmem: derived identifier failed validation")
	}
	var stamped bool
	if err := b.admin.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM sqlmem_meta.scope_schema s
		                  JOIN pg_catalog.pg_namespace n ON n.nspname = s.schema_name AND n.oid = s.schema_oid
		                 WHERE s.schema_name = $1 AND s.version = $2)
		    AND EXISTS (SELECT 1 FROM sqlmem_meta.scope_split WHERE schema_name = $3)`,
		docSchema, stamp, agentSchema).Scan(&stamped); err != nil {
		return false, fmt.Errorf("sqlmem: read the scope's schema stamp: %w", err)
	}
	return stamped, nil
}

// stampSchema records the version the scope's doc schema was provisioned at. A
// schema dropped in the meantime gets no stamp.
func (b *postgresBackend) stampSchema(ctx context.Context, key ScopeKey, stamp string) error {
	agentSchema, _, err := b.names.names(key.wholeScope())
	if err != nil {
		return err
	}
	docSchema, _, ok := pgDocPair(agentSchema)
	if !ok {
		return fmt.Errorf("sqlmem: derived identifier failed validation")
	}
	if _, err := b.admin.ExecContext(ctx,
		`INSERT INTO sqlmem_meta.scope_schema (schema_name, schema_oid, version, updated_at)
		 SELECT nspname, oid, $2, now() FROM pg_catalog.pg_namespace WHERE nspname = $1
		 ON CONFLICT (schema_name) DO UPDATE
		    SET schema_oid = EXCLUDED.schema_oid, version = EXCLUDED.version, updated_at = EXCLUDED.updated_at`,
		docSchema, stamp); err != nil {
		return fmt.Errorf("sqlmem: record the scope's schema stamp: %w", err)
	}
	return nil
}

// unstampSchema removes a doc schema's stamp, so the next process provisions the
// scope in full.
func (b *postgresBackend) unstampSchema(ctx context.Context, docSchema string) error {
	if _, err := b.admin.ExecContext(ctx, `DELETE FROM sqlmem_meta.scope_schema WHERE schema_name = $1`, docSchema); err != nil {
		return fmt.Errorf("sqlmem: clear the scope's schema stamp: %w", err)
	}
	return nil
}
