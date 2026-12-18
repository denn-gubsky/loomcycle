package appgrant

import (
	"strings"
)

// SQLKind is what a sql_exec statement needs in a program's grant.
type SQLKind uint8

const (
	// SQLWrite needs sql_exec: INSERT, UPDATE, DELETE, REPLACE or MERGE.
	SQLWrite SQLKind = iota + 1
	// SQLDefine needs define (A1 §1): CREATE, ALTER, DROP, TRUNCATE,
	// COMMENT, GRANT, REVOKE.
	SQLDefine
)

var defineKeywords = map[string]bool{
	"CREATE": true, "ALTER": true, "DROP": true, "TRUNCATE": true,
	"COMMENT": true, "GRANT": true, "REVOKE": true,
}

// writeKeywords is an allowlist, not "everything that is not DDL": a
// statement that is neither (PRAGMA, ATTACH, VACUUM, SET, COPY, DO, CALL, a
// SELECT INTO that makes a table, ...) is refused rather than guessed at.
// WITH is left out: what follows its CTE list can be a SELECT INTO, which
// makes a table in Postgres, and telling that apart needs a parser.
var writeKeywords = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "REPLACE": true, "MERGE": true,
}

// ClassifySQL places one sql_exec statement by its first keyword, past
// leading whitespace and comments, in any case. More than one statement is
// refused, as is a statement whose text the scanner cannot finish (an
// unterminated string, identifier or comment): a ; it could not see would
// be a second statement it did not classify.
//
// The two backends quote differently (Postgres has E-prefixed escape strings and
// dollar quoting, SQLite has backquoted and bracketed identifiers), and a text one of them reads as
// a string the other may read as code. So the statement is scanned once as
// each, and both readings must find one statement with the same first word.
func ClassifySQL(stmt string) (SQLKind, *Error) {
	var kw string
	for i, d := range []dialect{postgres, sqlite} {
		body, err := singleStatement(stmt, d)
		if err != nil {
			return 0, err
		}
		w := strings.ToUpper(firstWord(body))
		if i > 0 && w != kw {
			return 0, refuse(RefuseSQLUnclassifiable, "sql_exec: the statement reads differently on the two database backends")
		}
		kw = w
	}
	switch {
	case defineKeywords[kw]:
		return SQLDefine, nil
	case writeKeywords[kw]:
		return SQLWrite, nil
	case kw == "":
		return 0, refuse(RefuseSQLUnclassifiable, "sql_exec: the statement is empty")
	}
	return 0, refuse(RefuseSQLUnclassifiable, "sql_exec: a %s statement is not offered to programs (a write needs INSERT, UPDATE, DELETE, REPLACE or MERGE; DDL needs CREATE, ALTER, DROP, TRUNCATE, COMMENT, GRANT or REVOKE)", kw)
}

// dialect is what one backend's lexer quotes beyond '...' strings, "..."
// identifiers and the two comment forms.
type dialect struct {
	// escapes: E'...' strings take backslash escapes (Postgres).
	escapes bool
	// dollar: $tag$...$tag$ quoting (Postgres).
	dollar bool
	// brackets: `...` and [...] identifiers (SQLite).
	brackets bool
	// crEndsComment: a -- comment ends at \r as well as \n (Postgres's
	// lexer; SQLite's ends at \n only), so a bare \r can hide a statement
	// from one reading.
	crEndsComment bool
}

var (
	postgres = dialect{escapes: true, dollar: true, crEndsComment: true}
	sqlite   = dialect{brackets: true}
)

// singleStatement scans stmt as dialect d lexes it and returns the text from
// its first token on, or a refusal when a ; ends one statement and anything
// but whitespace and comments follows it. A block comment holding a second
// /* is refused: Postgres nests block comments and SQLite ends one at the
// first */, so the two would read different text as code.
func singleStatement(s string, d dialect) (string, *Error) {
	start := -1    // the first byte of the first token
	ended := false // a ; has ended a statement
	i, n := 0, len(s)
	for i < n {
		c := s[i]
		switch {
		case c == '-' && i+1 < n && s[i+1] == '-':
			end := "\n"
			if d.crEndsComment {
				end = "\r\n"
			}
			j := strings.IndexAny(s[i:], end)
			if j < 0 {
				i = n
			} else {
				i += j + 1
			}
			continue
		case c == '/' && i+1 < n && s[i+1] == '*':
			body := s[i+2:]
			end := strings.Index(body, "*/")
			if end < 0 {
				return "", refuse(RefuseSQLUnclassifiable, "sql_exec: an unterminated comment")
			}
			// Through the closer: in "/*/" an opener shares its / with a
			// closer, and Postgres would open there where SQLite closes.
			if strings.Contains(body[:end+2], "/*") {
				return "", refuse(RefuseSQLUnclassifiable, "sql_exec: a block comment holding /* reads differently on the two database backends")
			}
			i += 2 + end + 2
			continue
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			i++
			continue
		case c == ';':
			if start >= 0 {
				ended = true
			}
			i++
			continue
		}
		// Anything else is a token.
		if ended {
			return "", refuse(RefuseSQLUnclassifiable, "sql_exec: more than one statement; send one per call")
		}
		if start < 0 {
			start = i
		}
		next, err := skipToken(s, i, d)
		if err != nil {
			return "", err
		}
		i = next
	}
	if start < 0 {
		return "", nil
	}
	return s[start:], nil
}

// skipToken returns the index just past the token or quoted run at i.
func skipToken(s string, i int, d dialect) (int, *Error) {
	n := len(s)
	c := s[i]
	switch {
	case d.escapes && (c == 'E' || c == 'e') && i+1 < n && s[i+1] == '\'' && !identByte(s, i-1):
		return skipQuoted(s, i+1, '\'', true)
	case c == '\'':
		return skipQuoted(s, i, '\'', false)
	case c == '"':
		return skipQuoted(s, i, '"', false)
	case d.brackets && c == '`':
		return skipQuoted(s, i, '`', false)
	case d.brackets && c == '[':
		j := strings.IndexByte(s[i+1:], ']')
		if j < 0 {
			return 0, refuse(RefuseSQLUnclassifiable, "sql_exec: an unterminated [identifier]")
		}
		return i + 1 + j + 1, nil
	case d.dollar && c == '$' && !identByte(s, i-1):
		if tag, ok := dollarTag(s, i); ok {
			j := strings.Index(s[i+len(tag):], tag)
			if j < 0 {
				return 0, refuse(RefuseSQLUnclassifiable, "sql_exec: an unterminated %s quoted string", tag)
			}
			return i + len(tag) + j + len(tag), nil
		}
	}
	return i + 1, nil
}

// skipQuoted skips a run quoted by q starting at s[i] == q. A doubled q is
// one character; with backslash, \ escapes the next byte too.
func skipQuoted(s string, i int, q byte, backslash bool) (int, *Error) {
	for j := i + 1; j < len(s); j++ {
		switch {
		case backslash && s[j] == '\\':
			j++
		case s[j] == q:
			if j+1 < len(s) && s[j+1] == q {
				j++
				continue
			}
			return j + 1, nil
		}
	}
	return 0, refuse(RefuseSQLUnclassifiable, "sql_exec: an unterminated %c quoted run", q)
}

// dollarTag reads a Postgres dollar-quote opener at s[i] == '$': $$ or
// $tag$ where tag is letters, digits and _ not starting with a digit.
func dollarTag(s string, i int) (string, bool) {
	for j := i + 1; j < len(s); j++ {
		c := s[j]
		switch {
		case c == '$':
			return s[i : j+1], true
		case c == '_' || (c|0x20 >= 'a' && c|0x20 <= 'z') || (j > i+1 && c >= '0' && c <= '9'):
		default:
			return "", false
		}
	}
	return "", false
}

// identByte reports whether s[i] continues an identifier, so E' and $ that
// follow one are not a string opener (name$1, typeE'...' is not SQL anyway).
func identByte(s string, i int) bool {
	if i < 0 {
		return false
	}
	c := s[i]
	return c == '_' || c == '$' || (c|0x20 >= 'a' && c|0x20 <= 'z') || (c >= '0' && c <= '9')
}

// firstWord is the leading run of ASCII letters of s.
func firstWord(s string) string {
	j := 0
	for j < len(s) && (s[j]|0x20 >= 'a' && s[j]|0x20 <= 'z') {
		j++
	}
	return s[:j]
}
