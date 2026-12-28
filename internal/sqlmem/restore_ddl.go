package sqlmem

import (
	"fmt"
	"strings"
)

// checkSQLiteDumpDDL refuses a dump whose schema statements are not what an
// export writes: single CREATE statements, as sqlite_master holds them. A
// snapshot is a file from outside, and the restore runs its statements on a
// connection of the runtime itself, where ATTACH or VACUUM INTO would create or
// open a file outside the scope. The agent's own statement floor refuses those;
// the restore goes further and takes CREATE only.
//
// Postgres checks less (pgDumpStmtRe): there the statements run as the scope's own
// login role, which can reach nothing but the scope.
func checkSQLiteDumpDDL(dump *ScopeDump) error {
	for _, stmts := range [][]string{dump.DDL, dump.PostDDL} {
		for i, stmt := range stmts {
			if err := validateStatementForDialect(stmt, false, dialectSQLite); err != nil {
				return fmt.Errorf("sqlmem: restore: schema statement %d of the dump is refused: %w", i, err)
			}
			kw := leadingKeywordRe.FindStringSubmatch(strings.TrimSpace(stripComments(stmt, false)))
			if kw == nil || !strings.EqualFold(kw[1], "create") {
				return fmt.Errorf("sqlmem: restore: schema statement %d of the dump is not a CREATE", i)
			}
		}
	}
	return nil
}
