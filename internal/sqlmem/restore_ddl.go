package sqlmem

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// restore_ddl.go refuses a dump whose schema statements are not what an export
// writes, before any of it runs. A snapshot is a file from outside, and its
// statements were shaped by an agent. Each must be exactly ONE statement of a form
// the export emits: a second statement behind a ';' would run too.
//
// On sqlite they run on a connection of the runtime itself, where ATTACH or VACUUM
// INTO would create or open a file outside the scope. On postgres everything a dump
// brings (schema statements, foreign keys, the comparison, the rows, the sequence
// positions) runs on the scope's own login role, which reaches nothing but the
// scope; the server's own role runs only fixed statements around it (provisioning,
// the split record), with no text of the dump.
//
// An expression inside an allowed form (a DEFAULT, a CHECK, an index) can still call
// a function the scope can call. The scope's agent could write the same.

// checkSQLiteDumpDDL takes CREATE TABLE with a column list, CREATE VIRTUAL TABLE,
// CREATE [UNIQUE] INDEX and CREATE VIEW, as sqlite_master holds them. A view is
// only stored: the restore reads none (sqliteTableState). A trigger is refused, as
// the agent's own statement floor refuses it: its body holds statements of its own.
// So is CREATE TABLE … AS SELECT, which sqlite_master never holds.
func checkSQLiteDumpDDL(dump *ScopeDump) error {
	for _, stmts := range [][]string{dump.DDL, dump.PostDDL} {
		for i, stmt := range stmts {
			// One statement, and none of the agent floor's denied forms.
			if err := validateStatementForDialect(stmt, false, dialectSQLite); err != nil {
				return fmt.Errorf("sqlmem: restore: schema statement %d of the dump is refused: %w", i, err)
			}
			if !sqliteDumpForm(widthTokens(stripComments(stmt, false), false)) {
				return fmt.Errorf("sqlmem: restore: schema statement %d of the dump is not one an export writes", i)
			}
		}
	}
	return nil
}

func sqliteDumpForm(toks []widthToken) bool {
	f := ddlForm{toks}
	if !f.words("create") {
		return false
	}
	if f.words("virtual", "table") || f.words("index") || f.words("unique", "index") || f.words("view") {
		return true
	}
	if !f.words("table") {
		return false
	}
	f.words("if", "not", "exists")
	return f.name() && len(f.toks) > 0 && f.toks[0].is("(")
}

func checkPGDumpDDL(dump *ScopeDump) error {
	for post, stmts := range [][]string{dump.DDL, dump.PostDDL} {
		for i, stmt := range stmts {
			if post == 0 && pgSetvalRe.MatchString(stmt) {
				continue
			}
			if err := checkPGDumpStmt(stmt); err != nil {
				return fmt.Errorf("sqlmem: restore: schema statement %d of the dump is refused: %w", i, err)
			}
		}
	}
	return nil
}

// checkPGDumpStmt takes CREATE TYPE … AS ENUM (…), CREATE SEQUENCE, CREATE TABLE
// with a column list and nothing after it, CREATE [UNIQUE] INDEX … ON … USING …,
// and ALTER TABLE … ADD CONSTRAINT with one of the five kinds and no second action.
// The sequence positions (pgSetvalRe) are the caller's. That is the check; the
// denied functions are a second line, for the expressions inside these forms.
//
// The statement is read with standard_conforming_strings on, as the load sets it.
func checkPGDumpStmt(stmt string) error {
	toks, err := pgTokens(stmt, false)
	if err != nil {
		return err
	}
	depth := 0
	for i, t := range toks {
		if err := pgDeniedNameAt(toks, i); err != nil {
			return err
		}
		switch {
		case t.is(";"):
			return refuse("it holds more than one statement")
		case t.is("("):
			depth++
		case t.is(")"):
			depth--
		}
		if depth < 0 {
			return refuse("its parentheses do not match")
		}
	}
	if depth != 0 || !pgDumpForm(toks) {
		return refuse("it is not one an export writes")
	}
	return nil
}

func pgDumpForm(toks []widthToken) bool {
	f := ddlForm{toks}
	switch {
	case f.words("create", "type"):
		return f.name() && f.words("as", "enum") && f.onlyAList()
	case f.words("create", "sequence"):
		f.words("if", "not", "exists")
		return f.name() && len(f.toks) == 0
	case f.words("create", "table"):
		return f.name() && f.onlyAList()
	case f.words("create", "index"), f.words("create", "unique", "index"):
		if !f.name() || !f.words("on") {
			return false
		}
		f.words("only")
		return f.name() && f.words("using") && f.name() && len(f.toks) > 0 && f.toks[0].is("(")
	case f.words("alter", "table"):
		if !f.name() || !f.words("add", "constraint") || !f.name() ||
			!f.words("primary", "key") && !f.words("unique") && !f.words("check") && !f.words("exclude") && !f.words("foreign", "key") {
			return false
		}
		depth := 0
		for _, t := range f.toks {
			switch {
			case t.is("("):
				depth++
			case t.is(")"):
				depth--
			case t.is(",") && depth == 0:
				return false // a second action, such as DROP COLUMN
			}
		}
		return true
	}
	return false
}

func (t widthToken) is(punct string) bool { return t.kind == tokPunct && t.text == punct }

// ddlForm reads a statement's tokens from the front.
type ddlForm struct{ toks []widthToken }

// words takes the given keywords, all or none.
func (f *ddlForm) words(want ...string) bool {
	if len(f.toks) < len(want) {
		return false
	}
	for i, w := range want {
		if t := f.toks[i]; t.kind != tokIdent || t.quoted || !strings.EqualFold(t.text, w) {
			return false
		}
	}
	f.toks = f.toks[len(want):]
	return true
}

// name takes a name, with its schema if it has one. (sqlite allows '…' as a name.)
func (f *ddlForm) name() bool {
	one := func() bool {
		if len(f.toks) == 0 || f.toks[0].kind != tokIdent && f.toks[0].kind != tokString {
			return false
		}
		f.toks = f.toks[1:]
		return true
	}
	if !one() {
		return false
	}
	if len(f.toks) > 0 && f.toks[0].is(".") {
		f.toks = f.toks[1:]
		return one()
	}
	return true
}

// onlyAList reports whether one parenthesized list is all that is left.
func (f *ddlForm) onlyAList() bool {
	depth := 0
	for i, t := range f.toks {
		switch {
		case t.is("("):
			depth++
		case t.is(")"):
			depth--
		}
		if depth <= 0 {
			return i > 0 && i == len(f.toks)-1
		}
	}
	return false
}

// checkPGColumnTypes refuses a dump column type that is not a type's name: the
// comparison and the inserts write it into a cast. The server's own type parser
// decides, and runs nothing.
func checkPGColumnTypes(ctx context.Context, tx *sql.Tx, t TableDump) error {
	seen := map[string]bool{}
	for _, typ := range t.ColumnTypes {
		if seen[typ] {
			continue
		}
		seen[typ] = true
		var ok bool
		if err := tx.QueryRowContext(ctx, `SELECT pg_catalog.to_regtype($1::text) IS NOT NULL`, typ).Scan(&ok); err != nil {
			return fmt.Errorf("sqlmem: a column type of table %q in the dump: %w", t.Name, err)
		}
		if !ok {
			return fmt.Errorf("sqlmem: a column type of table %q in the dump is not the name of a type here", t.Name)
		}
	}
	return nil
}
