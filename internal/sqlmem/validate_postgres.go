package sqlmem

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
)

// validate_postgres.go — the postgres-dialect escape denies layered on the
// shared SQL floor. For the postgres tier the PRIMARY isolation is
// engine-enforced least privilege: a per-scope NOLOGIN role with USAGE only on
// its own schema, run inside a transaction the runtime pins with SET LOCAL ROLE
// / search_path / statement_timeout (a read-only transaction for sql_query, so
// any write — including SELECT … INTO — is refused by the engine). These
// statement-level denies are DEFENSE-IN-DEPTH: they give a clear model-facing
// error and guard a mis-provisioned role.
//
// Most leading-keyword escapes are ALREADY blocked by the shared closed
// allow-sets: sql_exec accepts only create/drop/alter/insert/update/delete/
// replace/with, and sql_query only select/with — so COPY, SET, RESET, GRANT,
// REVOKE, DO, CALL, LOAD, TRUNCATE, VACUUM, etc. never reach here. What the
// allow-sets do NOT catch (because their leading keyword IS allowed) are:
//   - CREATE EXTENSION / LANGUAGE / SERVER / FOREIGN … / PUBLICATION /
//     SUBSCRIPTION and ALTER SYSTEM / ROLE / DATABASE / USER / GROUP /
//     TABLESPACE — code-load, connect-out, or privilege/config changes whose
//     leading CREATE/ALTER is otherwise legal for tables.
//   - a denied server-side FUNCTION nested inside an allowed SELECT
//     (pg_read_file, lo_import, dblink, pg_advisory_lock, …) — leading SELECT is
//     legal, the call is the escape.

// pgDangerousDDLRe matches CREATE/ALTER forms whose leading keyword is in the
// exec allow-set but which reach outside table storage. Anchored at the start
// of the (comment-stripped, trimmed) statement.
var pgDangerousDDLRe = regexp.MustCompile(
	`(?i)^\s*(?:create\s+(?:or\s+replace\s+)?(?:extension|language|server|foreign|publication|subscription)|alter\s+(?:system|role|database|user|group|tablespace))\b`,
)

// pgServerFnNames is the alternation of denied server-side function names
// (file I/O, large objects, cross-database links). Large objects are refused
// whole: they sit outside the scope's schema, its quota and its drop.
const pgServerFnNames = `pg_read_file|pg_read_binary_file|pg_stat_file|pg_ls_dir|pg_ls_logdir|pg_ls_waldir|pg_ls_tmpdir|lo_import|lo_export|lo_get|lo_put|lo_from_bytea|lo_creat|lo_create|lo_open|lo_close|loread|lowrite|lo_lseek|lo_lseek64|lo_tell|lo_tell64|lo_truncate|lo_truncate64|lo_unlink|dblink|dblink_connect|dblink_exec`

// pgAdvisoryFnPattern matches every advisory-lock function (pg_advisory_lock,
// pg_try_advisory_xact_lock_shared, pg_advisory_unlock_all, …). Their locks are
// shared by the whole server, the runtime's own provisioning locks included.
const pgAdvisoryFnPattern = `pg_(?:try_)?advisory_\w+`

var pgAdvisoryFnRe = regexp.MustCompile(`^` + pgAdvisoryFnPattern + `$`)

// pgQueryTextFnNames are the core functions that run SQL given to them as text,
// or read a table given by name: no check of names sees into the argument, so any
// other denied call could be made through one. The list was checked by calling
// every core function that takes text with SQL as the argument (Postgres 18).
const pgQueryTextFnNames = `query_to_xml|query_to_xmlschema|query_to_xml_and_xmlschema|` +
	`cursor_to_xml|cursor_to_xmlschema|` +
	`table_to_xml|table_to_xmlschema|table_to_xml_and_xmlschema|` +
	`schema_to_xml|schema_to_xmlschema|schema_to_xml_and_xmlschema|` +
	`database_to_xml|database_to_xmlschema|database_to_xml_and_xmlschema|` +
	`ts_stat|ts_rewrite`

// pgQueryTextFns is pgQueryTextFnNames as a set.
var pgQueryTextFns = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range strings.Split(pgQueryTextFnNames, "|") {
		m[n] = true
	}
	return m
}()

const pgDeniedCallPattern = pgServerFnNames + `|` + pgQueryTextFnNames + `|` + pgAdvisoryFnPattern

// pgServerFnRe matches a call to a denied server-side function anywhere in the
// statement. Applied to maskStringLiterals output so a value mentioning the
// name is not a false positive. It covers BOTH the bare name (word-boundary
// anchored, so a column like my_pg_read_file_flag is NOT matched) AND the
// DOUBLE-QUOTED identifier form: Postgres resolves a quoted identifier in call
// position as the function name, so `SELECT "pg_read_file"('x')` (or the
// schema-qualified `"pg_catalog"."pg_read_file"('x')`) is a genuine call —
// mirrors the sqlite loadExtensionRe handling of quoted forms (an avoidable
// asymmetry otherwise, and a live escape against a mis-provisioned role).
//
// The second form is attribute notation: Postgres runs a one-argument function
// written as a column of its argument, (expr).fn, with no "(" after the name.
var pgServerFnRe = regexp.MustCompile(
	`(?i)(?:\b(?:` + pgDeniedCallPattern + `)\b|"(?:` + pgDeniedCallPattern + `)")\s*\(` +
		`|\.\s*(?:(?:` + pgDeniedCallPattern + `)\b|"(?:` + pgDeniedCallPattern + `)")`,
)

// pgSetConfigRe matches a set_config(...) call: the one way a statement the
// allow-sets admit can change a setting for the session (SET and RESET never
// get through), such as raising the work_mem baked onto the scope role.
var pgSetConfigRe = regexp.MustCompile(`(?i)(?:\bset_config\b|"set_config")\s*\(`)

// pgUnicodeIdentRe matches a U&"…" identifier, whose \XXXX escapes spell any
// name (u&"\0073et_config" is set_config) past the name checks above.
var pgUnicodeIdentRe = regexp.MustCompile(`(?i)\bu&"`)

// routineSetsSetting reports a CREATE [OR REPLACE] FUNCTION/PROCEDURE or an
// ALTER FUNCTION/PROCEDURE/ROUTINE that carries a SET clause: the routine then
// runs with that setting changed. Bodies and string literals are tokens of
// their own (widthTokens), so a SET inside a body is not this clause.
//
// This is best effort, not the bound: a body can still change a setting itself
// (plpgsql EXECUTE 'SET …'), as any session of the role can. work_mem baked
// onto the scope role is a default the role can change; the bounds the role
// cannot change are statement_timeout's deadline (applied by the runtime, not
// only the role setting) and temp_file_limit (a superuser setting).
func routineSetsSetting(trimmed string) bool {
	toks := widthTokens(trimmed, true)
	if len(toks) < 2 || toks[0].kind != tokIdent {
		return false
	}
	lead := strings.ToLower(toks[0].text)
	if lead != "create" && lead != "alter" {
		return false
	}
	routine := false
	for _, t := range toks[1:min(len(toks), 5)] {
		switch strings.ToLower(t.text) {
		case "function", "procedure", "routine":
			routine = true
		}
	}
	if !routine {
		return false
	}
	for _, t := range toks {
		if t.kind == tokIdent && strings.EqualFold(t.text, "set") {
			return true
		}
	}
	return false
}

// pgDeniedFns are the server functions an agent statement may not call:
// file, large-object and cross-database I/O, and set_config (pgDeniedFn adds
// the advisory locks and the functions that run SQL given as text).
var pgDeniedFns = func() map[string]bool {
	m := map[string]bool{"set_config": true}
	for _, n := range strings.Split(pgServerFnNames, "|") {
		m[n] = true
	}
	return m
}()

// pgDeniedFn reports whether name, in lower case, is a function an agent
// statement may not call.
func pgDeniedFn(name string) bool {
	return pgDeniedFns[name] || pgQueryTextFns[name] || pgAdvisoryFnRe.MatchString(name)
}

// IsDeniedPostgresFunction reports whether name, in lower case, is a function no
// agent statement may call on the postgres tier. The one list: the validator, the
// shadowed reads and the Memory tool's document guard all go by it.
func IsDeniedPostgresFunction(name string) bool { return pgDeniedFn(name) }

// errDeniedFn is the refusal of a denied function.
func errDeniedFn(name string) error {
	switch {
	case name == "set_config":
		return refuse("set_config is denied — the scope's settings (memory, timeouts, search path) are fixed by the runtime")
	case pgQueryTextFns[name]:
		return refuse("%s is denied — it runs SQL given as text, or reads a table given by name, which cannot be checked; write the query itself", name)
	case pgAdvisoryFnRe.MatchString(name):
		return refuse("advisory locks are denied — they are shared by every scope on the database server; use a transaction (sql_begin) and row locks (SELECT … FOR UPDATE)")
	}
	return refuse("this statement calls a denied server-side function (file / large-object I/O or dblink) — it can read host files, store data outside the scope or connect to another database")
}

// pgDeniedNameAt refuses a call of a denied function whose name is the token at i,
// plain or quoted, schema-qualified or not, in either notation (fn(x), or (x).fn,
// which postgres runs as fn(x) for a one-argument function), and a U&"…" name, whose escapes could
// spell one. An agent's statement and a dump's (checkPGDumpStmt) both go by it. (A
// U&'…' string names no function, and ends where a plain one does.)
func pgDeniedNameAt(toks []widthToken, i int) error {
	t := toks[i]
	if t.kind != tokIdent {
		return nil
	}
	name := strings.ToLower(t.text)
	next := func(p string) bool { return i+1 < len(toks) && toks[i+1].is(p) }
	if (next("(") || i > 0 && toks[i-1].is(".")) && pgDeniedFn(name) {
		return errDeniedFn(name)
	}
	if !t.quoted && name == "u" && next("&") && i+2 < len(toks) && toks[i+2].kind == tokIdent && toks[i+2].quoted {
		return refuse(`U&"…" identifiers are denied — write the name plainly`)
	}
	return nil
}

// pgBodyCallsDenied reports whether a routine's body calls a denied function,
// as far as its text shows. The tokens see past comments; the regex also reads
// the strings inside the body, which EXECUTE may run, and a body that does not
// lex.
func pgBodyCallsDenied(body string) bool {
	if pgServerFnRe.MatchString(body) {
		return true
	}
	for _, backslash := range []bool{false, true} {
		toks, err := pgTokens(body, backslash)
		if err != nil {
			continue
		}
		for i := range toks {
			if pgDeniedNameAt(toks, i) != nil {
				return true
			}
		}
	}
	return false
}

// pgTokenDenies applies postgresStatementDenies' rules to pgTokens' reading
// of the raw statement. handled is false when the statement does not lex.
func pgTokenDenies(raw string, readOnly bool) (handled bool, err error) {
	var readings [2][]widthToken
	for i, backslash := range []bool{false, true} {
		toks, err := pgTokens(raw, backslash)
		if err != nil {
			return false, nil
		}
		readings[i] = toks
	}
	for _, toks := range readings {
		word := func(i int) string {
			if i >= 0 && i < len(toks) && toks[i].kind == tokIdent && !toks[i].quoted {
				return strings.ToLower(toks[i].text)
			}
			return ""
		}
		// The leading CREATE/ALTER forms that reach outside table storage.
		// The object type follows CREATE past OR REPLACE, TRUSTED, PROCEDURAL.
		lead, k := word(0), 1
		for lead == "create" && (word(k) == "or" || word(k) == "replace" || word(k) == "trusted" || word(k) == "procedural") {
			k++
		}
		next := word(k)
		switch {
		case lead == "create" && (next == "extension" || next == "language" || next == "server" || next == "foreign" || next == "publication" || next == "subscription"),
			lead == "alter" && (next == "system" || next == "role" || next == "database" || next == "user" || next == "group" || next == "tablespace"):
			return true, refuse("this CREATE/ALTER form is denied on the postgres tier — extensions, languages, foreign servers, replication, and system/role/database changes can escape the scope")
		}
		// named: the statement makes something that calls a function it only
		// names, with no "(" after it (CREATE OPERATOR … (FUNCTION = f)).
		routine, named := false, false
		for i := 1; i < min(len(toks), 5); i++ {
			switch word(i) {
			case "function", "procedure", "routine":
				routine = routine || lead == "create" || lead == "alter"
			case "operator", "aggregate":
				named = named || lead == "create"
			}
		}
		for i, t := range toks {
			// A routine's body is a string, and code. Best effort: a body may
			// build a call as text (postgres_shared_fns.go says what bounds it).
			if routine && t.kind == tokString && pgBodyCallsDenied(t.text) {
				return true, refuse("the function's body calls a denied server-side function (advisory locks, file / large-object I/O, dblink, set_config, or one that runs SQL given as text)")
			}
			if t.kind != tokIdent {
				continue
			}
			name := strings.ToLower(t.text)
			if err := pgDeniedNameAt(toks, i); err != nil {
				return true, err
			}
			if named && pgDeniedFn(name) {
				return true, errDeniedFn(name)
			}
			if routine && !t.quoted && name == "set" {
				return true, refuse("a function or procedure with a SET clause is denied — the scope's settings are fixed by the runtime")
			}
			if readOnly && !t.quoted && name == "into" {
				return true, refuse("SELECT … INTO creates a table — sql_query is read-only; use sql_exec (or CREATE TABLE AS) to write")
			}
		}
	}
	return true, nil
}

// pgSelectIntoRe matches a `SELECT … INTO <table>` (which CREATES a table — a
// WRITE) in a read-only statement. Anchored as whitespace-INTO-whitespace so a
// double-quoted column literally named "into" (`SELECT "into" FROM t`) is NOT a
// false positive. The auto-commit sql_query path also opens a read-only
// transaction (defense-in-depth), but an EXPLICIT transaction is read-WRITE, so
// the validator is the only layer that catches a write-via-sql_query inside a
// txn — hence this rule lives here (it hardens both paths).
var pgSelectIntoRe = regexp.MustCompile(`(?i)\sinto\s`)

// postgresStatementDenies applies the postgres-dialect escape denies to one
// already-shared-validated statement (trimmed = comment-stripped + trimmed).
func postgresStatementDenies(raw, trimmed string, readOnly bool) error {
	// When the statement reads cleanly with the shared lexer (every agent
	// statement does: lexAgentStatement refuses the rest first), the denies
	// read its tokens, in both string readings, so a literal the old mask
	// misreads ($$E'$$) cannot hide a call after it. The regexes below are the
	// fallback for a statement the lexer does not take, which only the
	// runtime's own statements reach.
	if handled, err := pgTokenDenies(raw, readOnly); handled {
		return err
	}
	if pgDangerousDDLRe.MatchString(trimmed) {
		return refuse("this CREATE/ALTER form is denied on the postgres tier — extensions, languages, foreign servers, replication, and system/role/database changes can escape the scope")
	}
	masked := maskStringLiterals(trimmed)
	if pgServerFnRe.MatchString(masked) {
		return refuse("this statement calls a denied server-side function (advisory locks, file / large-object I/O, dblink, or one that runs SQL given as text) — it can reach outside the scope")
	}
	if pgSetConfigRe.MatchString(masked) {
		return refuse("set_config is denied — the scope's settings (memory, timeouts, search path) are fixed by the runtime")
	}
	if pgUnicodeIdentRe.MatchString(masked) {
		return refuse(`U&"…" identifiers are denied — write the name plainly`)
	}
	if routineSetsSetting(trimmed) {
		return refuse("a function or procedure with a SET clause is denied — the scope's settings are fixed by the runtime")
	}
	// SELECT … INTO creates a table; refuse it on the read-only op (it is a
	// write the read-only-transaction backstop would catch on auto-commit but
	// NOT inside an explicit read-write transaction).
	if readOnly && pgSelectIntoRe.MatchString(masked) {
		return refuse("SELECT … INTO creates a table — sql_query is read-only; use sql_exec (or CREATE TABLE AS) to write")
	}
	return nil
}

// pgValueLimitMarker names the error wrapValueLimit raises, so the runtime can
// tell it from any other.
const pgValueLimitMarker = "loomcycle-sqlmem-value-limit"

// pgCheckWrappable refuses a statement that wrapValueLimit could not paste
// into its subquery and still run as written: parentheses must balance and
// never close more than they opened, and nothing may follow a ';'. Otherwise a
// statement such as "SELECT 1) AS z, (SELECT …" closes the wrapper's subquery
// and the row check applies to a different query than the one the validator
// approved.
//
// It reads the raw statement with postgres's own lexical rules (scan.l), not
// the shared comment stripper: '…' strings with a doubled quote, E'…' strings
// with backslash escapes, $tag$…$tag$ bodies (tags of letters, '_' and bytes
// >= 0x80; a '$' inside a name is not one, one after a number is), $N
// parameters, "…" identifiers, -- line comments ending at \n or \r and nested
// /* */ comments. It fails closed: anything left open at the end, and any
// construct it cannot be sure postgres reads the same way (a stray '$', a
// number or name run straight into a string), is refused.
//
// A session can turn standard_conforming_strings off (a function body may
// EXECUTE 'SET …'), and then a plain '…' string takes backslash escapes too.
// The statement is read both ways and must pass both.
func pgCheckWrappable(statement string) error {
	for _, backslash := range []bool{false, true} {
		toks, err := pgTokens(statement, backslash)
		if err != nil {
			return err
		}
		depth := 0
		for i, t := range toks {
			if t.kind != tokPunct {
				continue
			}
			switch t.text {
			case "(":
				depth++
			case ")":
				if depth--; depth < 0 {
					return refuse("the statement closes a parenthesis it did not open")
				}
			case ";":
				if i != len(toks)-1 {
					return refuse("only one SQL statement per call is allowed, with nothing after its ';'")
				}
			}
		}
		if depth != 0 {
			return refuse("the statement leaves a parenthesis open")
		}
	}
	return nil
}

// pgTokens splits a statement into tokens by postgres's lexical rules (see
// pgCheckWrappable), leaving out comments: names (tokIdent, quoted marked),
// numbers, strings (every literal form, dollar-quoted included), $N
// parameters (as names, so they never fold as constants) and single
// punctuation bytes. backslashStrings reads plain '…' strings as taking
// backslash escapes, as a session with standard_conforming_strings off does.
// It fails closed on anything it cannot be sure postgres reads the same way.
// Every postgres check on an agent statement reads these tokens, so none of
// them can disagree with another, or with the wrapper.
func pgTokens(statement string, backslashStrings bool) ([]widthToken, error) {
	s := statement
	var out []widthToken
	unterminated := refuse("the statement ends inside a string, quoted name or comment")
	unclear := func(what string) error {
		return refuse("%s is not read here the way postgres may read it; write it plainly", what)
	}
	escapedString := false // the next '…' is an E'…' string
	for i := 0; i < len(s); i++ {
		c := s[i]
		prefixed := escapedString
		escapedString = false
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			// A line comment ends at \n or \r, as postgres ends it.
			if k := strings.IndexAny(s[i:], "\r\n"); k >= 0 {
				i += k
			} else {
				i = len(s)
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			// Block comments nest, as in postgres.
			nest := 1
			for i += 2; nest > 0; i++ {
				if i+1 >= len(s) {
					return nil, unterminated
				}
				switch {
				case s[i] == '/' && s[i+1] == '*':
					nest++
					i++
				case s[i] == '*' && s[i+1] == '/':
					nest--
					i++
				}
			}
			i--
		case c == '\'':
			// Postgres reads '…' <line break> '…' as one literal, with the first
			// part's escapes. Reading each part alone would end it elsewhere, and
			// so take code for text. Without the line break it is a syntax error.
			if n := len(out); n > 0 && out[n-1].kind == tokString {
				return nil, unclear("a string straight after another string")
			}
			escapes := backslashStrings || prefixed
			var b strings.Builder
			j := i + 1
			for ; ; j++ {
				if j >= len(s) {
					return nil, unterminated
				}
				if escapes && s[j] == '\\' {
					if j+1 < len(s) {
						b.WriteByte(s[j+1])
					}
					j++
					continue
				}
				if s[j] == '\'' {
					if j+1 < len(s) && s[j+1] == '\'' {
						b.WriteByte('\'')
						j++
						continue
					}
					break
				}
				b.WriteByte(s[j])
			}
			out = append(out, widthToken{kind: tokString, text: b.String()})
			i = j
		case c == '"':
			var b strings.Builder
			j := i + 1
			for ; ; j++ {
				if j >= len(s) {
					return nil, unterminated
				}
				if s[j] == '"' {
					if j+1 < len(s) && s[j+1] == '"' {
						b.WriteByte('"')
						j++
						continue
					}
					break
				}
				b.WriteByte(s[j])
			}
			out = append(out, widthToken{kind: tokIdent, text: b.String(), quoted: true})
			i = j
		case c >= '0' && c <= '9' || c == '.' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9':
			// A number: digits, '_', '.', an exponent, or a 0x/0o/0b prefix.
			// One run straight into a name, a string or a '$' is read
			// differently by postgres versions (an error, two tokens, or a
			// dollar quote): refused.
			j := i + 1
			if c == '0' && j < len(s) && strings.IndexByte("xXoObB", s[j]) >= 0 {
				for j++; j < len(s) && (isHexDigit(s[j]) || s[j] == '_'); j++ {
				}
			} else {
				for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == '_' || s[j] == '.') {
					j++
				}
				if j < len(s) && (s[j] == 'e' || s[j] == 'E') {
					k := j + 1
					if k < len(s) && (s[k] == '+' || s[k] == '-') {
						k++
					}
					if k < len(s) && s[k] >= '0' && s[k] <= '9' {
						for j = k; j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == '_'); j++ {
						}
					}
				}
			}
			if j < len(s) && (pgIdentStart(s[j]) || s[j] == '\'' || s[j] == '"' || s[j] == '$') {
				return nil, unclear("a number run into a name, string or '$' (" + s[i:min(len(s), j+1)] + ")")
			}
			out = append(out, widthToken{kind: tokNumber, text: s[i:j]})
			i = j - 1
		case pgIdentStart(c):
			j := i + 1
			for j < len(s) && pgIdentCont(s[j]) {
				j++
			}
			if j < len(s) && s[j] == '\'' {
				// Only a one-letter prefix may run into a string: E'…' takes
				// backslash escapes, B'…' X'…' N'…' do not.
				switch w := s[i:j]; w {
				case "e", "E":
					escapedString = true
				case "b", "B", "x", "X", "n", "N":
				default:
					return nil, unclear("a string straight after the name " + w)
				}
			} else {
				out = append(out, widthToken{kind: tokIdent, text: s[i:j]})
			}
			i = j - 1
		case c == '$':
			if i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' {
				// A parameter, $N: a name to the checks, never a constant.
				j := i + 1
				for j < len(s) && s[j] >= '0' && s[j] <= '9' {
					j++
				}
				if j < len(s) && pgIdentCont(s[j]) {
					return nil, unclear("a parameter run into a name (" + s[i:min(len(s), j+1)] + ")")
				}
				out = append(out, widthToken{kind: tokIdent, text: s[i:j]})
				i = j - 1
				continue
			}
			tag, ok := dollarTagAt(s, i)
			if !ok {
				return nil, unclear("a '$' that is neither a parameter nor a dollar quote")
			}
			end := strings.Index(s[i+len(tag):], tag)
			if end < 0 {
				return nil, unterminated
			}
			out = append(out, widthToken{kind: tokString, text: s[i+len(tag) : i+len(tag)+end]})
			i += len(tag) + end + len(tag) - 1
		case c == '\\':
			// Postgres has no token that starts with a backslash outside a
			// string; it refuses the statement, and so does this.
			return nil, unclear("a backslash outside a string")
		default:
			out = append(out, widthToken{kind: tokPunct, text: s[i : i+1]})
		}
	}
	return out, nil
}

// pgCheckExec refuses a postgres write that could make the server send rows:
// sql_exec reports only the rows it changed, and the driver reads every row
// it is sent whole into the runtime's heap (no result cap on that path; it
// cannot be streamed away). So the statement, after an optional WITH list,
// must be INSERT, UPDATE, DELETE or MERGE, or DDL that is not CREATE RULE (a
// rule's SELECT action returns rows from a later write), and carry no
// RETURNING anywhere outside literals and quoted names. It reads the same
// tokens as the wrapper, in both string readings, and fails closed.
func pgCheckExec(statement string) error {
	for _, backslash := range []bool{false, true} {
		toks, err := pgTokens(statement, backslash)
		if err != nil {
			return err
		}
		word := func(i int) string {
			if i < len(toks) && toks[i].kind == tokIdent && !toks[i].quoted {
				return strings.ToLower(toks[i].text)
			}
			return ""
		}
		for i := range toks {
			if word(i) == "returning" {
				return refuse("RETURNING is denied here — sql_exec reports the rows it changed; read them back with sql_query")
			}
		}
		// skipParens moves i past a balanced (…) group starting at i.
		skipParens := func(i int) (int, bool) {
			if i >= len(toks) || toks[i].kind != tokPunct || toks[i].text != "(" {
				return i, false
			}
			depth := 0
			for ; i < len(toks); i++ {
				if toks[i].kind == tokPunct {
					switch toks[i].text {
					case "(":
						depth++
					case ")":
						if depth--; depth == 0 {
							return i + 1, true
						}
					}
				}
			}
			return i, false
		}
		notWrite := refuse("sql_exec runs writes and DDL only; a statement that returns rows belongs in sql_query")
		i := 0
		if word(0) == "with" {
			i = 1
			if word(i) == "recursive" {
				i++
			}
			for {
				if i >= len(toks) || toks[i].kind != tokIdent {
					return notWrite
				}
				i++
				if i < len(toks) && toks[i].text == "(" {
					var ok bool
					if i, ok = skipParens(i); !ok {
						return notWrite
					}
				}
				if word(i) != "as" {
					return notWrite
				}
				i++
				if word(i) == "not" {
					i++
				}
				if word(i) == "materialized" {
					i++
				}
				var ok bool
				if i, ok = skipParens(i); !ok {
					return notWrite
				}
				if i < len(toks) && toks[i].kind == tokPunct && toks[i].text == "," {
					i++
					continue
				}
				break
			}
			switch word(i) {
			case "insert", "update", "delete", "merge":
			default:
				return notWrite
			}
			continue
		}
		switch word(0) {
		case "insert", "update", "delete", "merge", "drop", "alter":
		case "create":
			for j := 1; j < min(len(toks), 4); j++ {
				if word(j) == "rule" {
					return refuse("CREATE RULE is denied — a rule's action can return rows from a later write")
				}
			}
		default:
			return notWrite
		}
	}
	return nil
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// wrapValueLimit runs an agent's read-only statement inside a query that makes
// the server refuse any row whose text form is over limit bytes, before the
// row is sent: postgres has no per-value limit, and the driver reads a whole
// row into the runtime's heap before the result cap can measure it.
//
// The statement must pass pgCheckWrappable first.
//
// The row is measured as ROW(loomcycle_q.*), never the bare alias: postgres
// resolves a bare loomcycle_q to a COLUMN of that name before the whole-row
// alias, and the statement may name one.
//
// The refusal is a cast of a marker string to integer, made to depend on the
// row so the planner cannot fold it into an error at plan time. The outer
// query keeps the statement's columns (q.*), names and, as postgres runs a
// plain subquery scan, its order. A trailing ';' is dropped, and the closing
// parenthesis goes on a line of its own so a trailing line comment cannot
// swallow it.
func wrapValueLimit(statement string, limit int) string {
	stmt := strings.TrimSpace(statement)
	for strings.HasSuffix(stmt, ";") {
		stmt = strings.TrimSpace(strings.TrimSuffix(stmt, ";"))
	}
	return fmt.Sprintf("SELECT loomcycle_q.* FROM (%s\n) AS loomcycle_q WHERE CASE WHEN octet_length(ROW(loomcycle_q.*)::text) > %d "+
		"THEN CAST('%s:' || octet_length(ROW(loomcycle_q.*)::text) AS integer) > 0 ELSE true END",
		stmt, limit, pgValueLimitMarker)
}

// cappedErr is valueLimitErr for an agent statement that ran on a postgres
// connection under the protocol cap (agentConn). A message over the cap can
// also surface later as database/sql's ErrBadConn, or since pgx v5.13 as
// pgconn.ErrConnClosed, once pgconn has closed the connection (a notice too
// large, mid-write or mid-transaction); that is the same refusal, said so the
// model can act on it.
func cappedErr(err error, limit int) error {
	if err != nil && (errors.Is(err, driver.ErrBadConn) || errors.Is(err, pgconn.ErrConnClosed)) {
		return refuse("a message from the database was over the %d-byte limit on one SQL Memory value (a row or a notice), or the connection was lost; the statement did not complete", limit)
	}
	return valueLimitErr(err, limit)
}

// valueLimitErr turns wrapValueLimit's refusal, or the protocol cap's
// (agentConn), into a statement error the model
// can act on; any other error is returned as it is.
func valueLimitErr(err error, limit int) error {
	var tooLong *pgproto3.ExceededMaxBodyLenErr
	if err != nil && (strings.Contains(err.Error(), pgValueLimitMarker) || errors.As(err, &tooLong)) {
		return refuse("a row of the result is over the %d-byte limit on one SQL Memory value; select less of it (substr, length) or fewer columns", limit)
	}
	return err
}
