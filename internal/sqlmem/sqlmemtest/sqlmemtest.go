// Package sqlmemtest opens SQL Memory for tests.
//
// Use New wherever a test needs SQL Memory. A test of how a scope's document
// tables are created, moved or migrated calls sqlmem.New itself.
package sqlmemtest

import "github.com/denn-gubsky/loomcycle/internal/sqlmem"

// templates is shared by the whole test process, or each Manager would provision
// its first scope in full again.
var templates = sqlmem.NewSchemaTemplates()

// New is sqlmem.New on the sqlite tier without flushes to disk, where a new
// scope's document tables are copied from the first one provisioned.
func New(cfg sqlmem.Config) (*sqlmem.Manager, error) {
	cfg.NoFlush = true
	cfg.SchemaTemplates = templates
	return sqlmem.New(cfg)
}
