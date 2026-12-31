package builtin

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
)

// document_schema_stamp.go — the version of the document schema, as postgres
// records it per scope (sqlmem.Manager.EnsureStamped, RFC JM §2).
//
// Nobody bumps a number: the stamp is a hash of everything provisionTables does,
// so a changed table or migration changes it and each scope is provisioned once
// more. The tables' text is hashed as it is. A migration is code, which a running
// binary cannot hash, so its source is hashed by a test into docMigrationsSum.

// docMigrationsSum is the hash of the migrations' source.
// TestDocSchemaStamp_MigrationsSumIsCurrent computes it and fails, printing the
// new value, when a migration changed and this did not.
const docMigrationsSum = "13e099842558a3025eac7395abcd6ba40c87f24b075b843d79b06c8e7deaf483"

var (
	docSchemaStampOnce sync.Once
	docSchemaStamps    map[string]string
)

// docSchemaStamp is the stamp of the document schema on a tier.
func docSchemaStamp(tier string) string {
	docSchemaStampOnce.Do(func() {
		docSchemaStamps = map[string]string{}
		for _, t := range []string{"sqlite", "postgres"} {
			h := sha256.New()
			for _, ddl := range append(append([]string{}, docSchemaDDL...), docTierDDL(t)...) {
				fmt.Fprintf(h, "%d:%s\n", len(ddl), ddl)
			}
			for _, m := range docMigrations() {
				fmt.Fprintf(h, "%s\n", m.name)
			}
			fmt.Fprintf(h, "%s\n", docMigrationsSum)
			docSchemaStamps[t] = hex.EncodeToString(h.Sum(nil))
		}
	})
	return docSchemaStamps[tier]
}
