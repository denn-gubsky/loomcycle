package redact

import (
	"regexp"
	"strings"
)

// The assignment rule: `name=value`, `name: value` and `"name": "value"`,
// where the NAME says the value is a secret. The name is kept and the value
// masked.
//
// The vocabulary, matched on the WORDS of a name (split at _ - and camelCase,
// trailing digits dropped, case ignored), so any prefix or suffix is allowed:
//
//   - always a secret: password, passwd, pwd, passphrase, secret, token, and
//     key after a qualifier in strongKeyWords (api_key, SECRET_KEY,
//     privateKey). Also a word that ends in one of them (PGPASSWORD,
//     authtoken, clientsecret).
//   - a secret when the value also looks opaque: auth, credential,
//     credentials, and key after any other word in an ALL_CAPS name
//     (STRIPE_KEY). These names often hold a mode, a label or a lookup key,
//     and never count on their own (key: x, auth: none).
//
// Not a secret: a plural count (max_tokens), another word that only contains
// one (secretary, tokenizer), and a name whose last word describes the secret
// instead of holding it (descriptorWords: token_count, password_hint_shown,
// client_secret_env, token_url).

// maxAssignNameLen bounds the walk back over a name, which keeps the scan
// linear on a long run of name characters.
const maxAssignNameLen = 128

const assignMarker = "[redacted]"

type nameClass int

const (
	nameOrdinary   nameClass = iota
	nameSecret               // the value is a secret
	nameWeak                 // a secret only if the value looks opaque
	nameWorkingDir           // pwd: a password, or the shell's working directory
	nameAuthHeader           // Authorization: the header rule masks `scheme value`
)

func wordSet(words string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(words) {
		m[w] = true
	}
	return m
}

var (
	secretSuffixes = []string{
		"password", "passwd", "passphrase", "secret", "token",
		"apikey", "secretkey", "accesskey", "privatekey",
	}

	// strongKeyWords make a following "key" a secret whatever its value.
	strongKeyWords = wordSet(`api secret access private signing encryption
		master account auth`)

	// ordinaryKeyWords make a following "key" an identifier.
	ordinaryKeyWords = wordSet(`public primary foreign cache sort partition
		idempotency dedup object row map group lock routing index registry`)

	// ordinaryTokenWords make a following "token" a cursor or a model token.
	ordinaryTokenWords = wordSet(`page next continuation cancel cancellation
		delta eos bos pad unk stop max min per num special`)

	// descriptorWords, as a name's last word, say the value is about a secret.
	descriptorWords = wordSet(`count counts hint shown type kind id ids name
		names url uri endpoint env length len size limit limits max min budget
		usage used total remaining ttl expires expiry expiration in at by date
		time seconds minutes hours days ms path file dir policy field header
		status state enabled disabled required optional valid scope scopes
		prefix suffix label format method methods mode algorithm alg version
		source strategy index position rate cost price window placeholder
		pattern regex message error issuer audience role ref`)

	// plainValues say nothing secret: a switch, an absent value, or a type in
	// a schema or a declaration.
	plainValues = wordSet(`true false yes no on off null nil none undefined
		string str bool boolean int integer number any object required optional`)
)

// referenceRe matches, at the start of a value, a complete expression that
// names where the secret is instead of being it: a credential reference, an
// environment variable or a plain template variable. One that carries a
// literal (${NAME:-default}, $(echo x), {{ x | default "y" }}) is not here,
// since the literal may be the secret.
var referenceRe = regexp.MustCompile(`^(?:\$(?:cred|ghapp|oauth):[A-Za-z0-9_-]{1,128}` +
	`|\$\{[A-Za-z0-9_.]{1,128}\}|\$[A-Z_][A-Z0-9_]{0,127}` +
	`|\$?\{\{[ \t]{0,8}[A-Za-z0-9_.]{1,128}[ \t]{0,8}\}\}` +
	`|(?:process|import\.meta)\.env\.[A-Za-z0-9_]{1,128}` +
	`|(?:os\.Getenv|os\.getenv|os\.environ\.get)\(\\?["'][A-Za-z0-9_]{1,128}\\?["']\)` +
	`|os\.environ\[\\?["'][A-Za-z0-9_]{1,128}\\?["']\])`)

// maxReferenceLen is more than the longest referenceRe match, so matching
// against that much of the text is enough and costs a constant.
const maxReferenceLen = 256

// fallbackRe matches the operator between a reference and its default.
var fallbackRe = regexp.MustCompile(`^[ \t]{0,8}(?:\|\||\?\?|or[ \t])[ \t]{0,8}`)

// callRe matches a function call without a literal (`token = getToken(ctx)`).
var callRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*\((?:[A-Za-z_][A-Za-z0-9_.]*)?\)+;?$`)

// maxPlainValueLen is more than the longest plainValues word and its
// punctuation.
const maxPlainValueLen = 16

// maxExpressionLen bounds the search for the end of a $(…), ${…}, {{…}} or
// call that holds a literal.
const maxExpressionLen = 1024

// referenceLen returns the length of the reference s[i:] starts with, or 0.
func referenceLen(s string, i int) int {
	return len(referenceRe.FindString(s[i:min(len(s), i+maxReferenceLen)]))
}

func isNameByte(c byte) bool {
	return c == '-' || c == '_' || isDigit(c) || isLetter(c)
}

func isDigit(c byte) bool  { return '0' <= c && c <= '9' }
func isLetter(c byte) bool { return 'a' <= c|0x20 && c|0x20 <= 'z' }
func isUpper(c byte) bool  { return 'A' <= c && c <= 'Z' }
func isBlank(c byte) bool  { return c == ' ' || c == '\t' }
func isQuote(c byte) bool  { return c == '"' || c == '\'' }

// nameWords splits a name into lower-case words without trailing digits.
func nameWords(name string) []string {
	var words []string
	start := 0
	flush := func(end int) {
		if w := strings.TrimRight(name[start:end], "0123456789"); w != "" {
			words = append(words, strings.ToLower(w))
		}
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case !isDigit(c) && !isLetter(c):
			flush(i)
			start = i + 1
		case i > start && isUpper(c) && (!isUpper(name[i-1]) ||
			i+1 < len(name) && isLetter(name[i+1]) && !isUpper(name[i+1])):
			flush(i) // fooBar → foo Bar, APIKey → API Key
			start = i
		}
	}
	flush(len(name))
	return words
}

// classifyName judges a name by its last vocabulary word.
func classifyName(name string) nameClass {
	words := nameWords(name)
	if len(words) == 0 || descriptorWords[words[len(words)-1]] {
		return nameOrdinary
	}
	for i := len(words) - 1; i >= 0; i-- {
		prev := ""
		if i > 0 {
			prev = words[i-1]
		}
		switch w := words[i]; w {
		case "authorization":
			return nameAuthHeader
		case "pwd":
			return nameWorkingDir
		case "auth", "credential", "credentials":
			if prev != "" || strings.HasPrefix(name, "_") {
				return nameWeak
			}
			return nameOrdinary
		case "key":
			if strongKeyWords[prev] {
				return nameSecret
			}
			if prev != "" && !ordinaryKeyWords[prev] && strings.ToUpper(name) == name {
				return nameWeak
			}
			return nameOrdinary
		case "token":
			if ordinaryTokenWords[prev] {
				return nameOrdinary
			}
			return nameSecret
		default:
			for _, suffix := range secretSuffixes {
				if strings.HasSuffix(w, suffix) {
					return nameSecret
				}
			}
		}
	}
	return nameOrdinary
}

// isMarker reports whether v is one whole marker an earlier tier left.
func isMarker(v string) bool {
	return strings.HasPrefix(v, "[redacted") && strings.IndexByte(v, ']') == len(v)-1
}

// secretValue reports whether v, held under a name of class c, is a secret.
func secretValue(c nameClass, v string) bool {
	if c == nameOrdinary || v == "" || isMarker(v) || referenceLen(v, 0) == len(v) ||
		len(v) <= maxPlainValueLen && plainValues[strings.ToLower(strings.TrimRight(v, ";)?"))] {
		return false
	}
	switch c {
	case nameWeak:
		return looksOpaque(v)
	case nameWorkingDir:
		return !looksLikePath(v)
	case nameAuthHeader:
		return !strings.ContainsAny(v, " \t")
	}
	return true
}

// looksLikePath looks at the start of v only.
func looksLikePath(v string) bool {
	return v != "" && (v[0] == '/' || v[0] == '~' || v[0] == '.' ||
		len(v) > 2 && isLetter(v[0]) && v[1] == ':' && (v[2] == '\\' || v[2] == '/'))
}

// looksLikeLocation reports whether v starts as a path or a URL.
func looksLikeLocation(v string) bool {
	return looksLikePath(v) || strings.Contains(v[:min(len(v), 16)], "://")
}

// looksOpaque reports whether v reads as a generated value, not a word, a
// number, a path or a URL.
func looksOpaque(v string) bool {
	if len(v) < 8 || looksLikeLocation(v) || strings.ContainsAny(v, " \t") {
		return false
	}
	digits := 0
	for i := 0; i < len(v); i++ {
		if isDigit(v[i]) {
			digits++
		}
	}
	return digits > 0 && digits < len(v) || digits == 0 && len(v) >= 24
}

// assignedName returns the name that ends just before the delimiter at s[i],
// past blanks and a closing (possibly escaped) quote.
func assignedName(s string, i int) string {
	for i > 0 && isBlank(s[i-1]) {
		i--
	}
	if i > 0 && isQuote(s[i-1]) {
		i--
		for i > 0 && s[i-1] == '\\' {
			i--
		}
	}
	end := i
	for i > 0 && end-i < maxAssignNameLen && isNameByte(s[i-1]) {
		i--
	}
	return s[i:end]
}

// skipToValue returns where a value after s[i] starts. It may sit on the next
// line only when that line is indented (YAML's `password:\n  value`): a fence
// tag always starts its line, so an indented continuation can never be one.
func skipToValue(s string, i int) (start int, nextLine bool) {
	for i < len(s) && isBlank(s[i]) {
		i++
	}
	j := i
	if j < len(s) && s[j] == '\r' {
		j++
	}
	if j+1 < len(s) && s[j] == '\n' && isBlank(s[j+1]) {
		for j++; j < len(s) && isBlank(s[j]); j++ {
		}
		return j, true
	}
	return i, false
}

// quotedValue returns the bounds of the value of a quoted string opening at
// s[i], or ok=false when no quote opens there or it does not close on its
// line. A quote opened as \" (JSON inside a JSON string) is closed by \".
func quotedValue(s string, i int) (start, end int, ok bool) {
	open := i
	for i < len(s) && s[i] == '\\' {
		i++
	}
	// JSON nested deeper than three times (seven backslashes) is not followed.
	if i >= len(s) || !isQuote(s[i]) && s[i] != '`' || i-open > 7 {
		return 0, 0, false
	}
	depth, quote := i-open, s[i]
	start = i + 1
	for i = start; i < len(s) && s[i] != '\n' && s[i] != '\r'; i++ {
		run := i
		for i < len(s) && s[i] == '\\' {
			i++
		}
		if i >= len(s) || s[i] == '\n' || s[i] == '\r' {
			return 0, 0, false
		}
		if n := i - run; s[i] == quote && (n <= depth || depth == 0 && n%2 == 0) {
			if depth == 0 {
				return start, i, true
			}
			return start, run, true
		}
	}
	return 0, 0, false
}

// bareValueEnd returns where the unquoted value starting at s[i] ends.
func bareValueEnd(s string, i int) int {
	if n := strings.IndexAny(s[i:], " \t\r\n\f\v\"',}[]\\"); n >= 0 {
		return i + n
	}
	return len(s)
}

// closeOf returns the index after the bracket that closes the one at s[i], or
// -1 when it does not close on its line within maxExpressionLen.
func closeOf(s string, i int) int {
	open, depth := s[i], 0
	shut := byte(')')
	if open == '{' {
		shut = '}'
	}
	for end := min(len(s), i+maxExpressionLen); i < end && s[i] != '\n' && s[i] != '\r'; i++ {
		switch s[i] {
		case open:
			depth++
		case shut:
			if depth--; depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

// opensObject reports whether the { at s[i] opens a JSON or code object
// rather than a value that happens to start with a brace.
func opensObject(s string, i int) bool {
	if i+1 >= len(s) {
		return true
	}
	switch c := s[i+1]; c {
	case ' ', '\t', '\r', '\n', '"', '\'', '}':
		return true
	case '\\':
		return i+2 < len(s) && (s[i+2] == '"' || s[i+2] == 'n' || s[i+2] == '\\')
	}
	return false
}

// endsValue reports whether nothing of an unquoted value is left at s[i].
func endsValue(s string, i int) bool {
	for i < len(s) && (s[i] == ';' || s[i] == ')') {
		i++
	}
	return i == len(s) || strings.IndexByte(" \t\r\n\f\v\"',}[]\\`", s[i]) >= 0
}

// expressionEnd returns where a $(…), ${…}, {{…}}, {…} or call holding a
// literal that starts at s[i] ends, any text joined to it included, or -1 when
// s[i] starts none of them. bare is where the value would end as plain text.
func expressionEnd(s string, i, bare int) int {
	open := i
	if s[i] == '$' && i+1 < len(s) {
		open++
	}
	switch {
	case s[open] == '{' || s[open] == '(' && open > i:
	case bare > i && bare < len(s) && s[bare-1] == '(' && (isQuote(s[bare]) || s[bare] == '\\'):
		open = bare - 1
	default:
		return -1
	}
	if end := closeOf(s, open); end >= 0 {
		return bareValueEnd(s, end)
	}
	if s[open] == '(' && open == i+1 {
		// $(echo secret, cut off: take the words up to a quote or the line end.
		if n := strings.IndexAny(s[i:], "\r\n\"'\\"); n >= 0 {
			return i + n
		}
		return len(s)
	}
	return bare
}

// secretAssignment judges the delimiter at s[i] and returns the bounds of the
// value to mask.
//
// Rejecting a value must cost a constant, not the length of the value: the
// scan goes on inside it, and a text of `pwd=/pwd=/…` is rejected at every
// delimiter. So whatever can reject a long unquoted value looks at its start,
// before its end is searched for.
func secretAssignment(s string, i int) (start, end int, ok bool) {
	class := classifyName(assignedName(s, i))
	if class == nameOrdinary {
		return 0, 0, false
	}
	// := == === and => are one operator with the character that began it.
	op := i + 1
	for op < len(s) && op < i+3 && (s[op] == '=' || s[op] == '>' && s[i] == '=') {
		op++
	}
	start, nextLine := skipToValue(s, op)
	if from, to, quoted := quotedValue(s, start); quoted {
		if strings.HasPrefix(s[from:to], "$(") {
			// "$(echo "x")": the quote inside is not the closing one.
			if c := closeOf(s, from+1); c > to && c < len(s) && s[c] == s[from-1] {
				to = c
			}
			return from, to, true
		}
		return from, to, secretValue(class, s[from:to])
	}
	if class == nameAuthHeader {
		return 0, 0, false // the header rule handles an unquoted header
	}
	for start < len(s) && (s[start] == '\\' || isQuote(s[start])) {
		start++ // a string cut off before its closing quote
	}
	if start == len(s) {
		return 0, 0, false
	}
	if n := referenceLen(s, start); n > 0 {
		after := start + n
		if m := fallbackRe.FindString(s[after:min(len(s), after+32)]); m != "" {
			// process.env.X || "default": the default may be the secret.
			from, to, quoted := quotedValue(s, after+len(m))
			return from, to, quoted && secretValue(class, s[from:to])
		}
		if endsValue(s, after) {
			return 0, 0, false
		}
	}
	head := s[start:min(len(s), start+16)]
	switch {
	case s[start] == '{' && opensObject(s, start),
		nextLine && s[start] == '#',
		class == nameWorkingDir && looksLikePath(head),
		class == nameWeak && looksLikeLocation(head):
		return 0, 0, false
	}
	end = bareValueEnd(s, start)
	v := s[start:end]
	if !nextLine && (v == "|" || v == ">" || v == "|-" || v == ">-") {
		// A YAML block scalar: the value is the indented line below.
		if start, nextLine = skipToValue(s, end); !nextLine {
			return 0, 0, false
		}
		end = bareValueEnd(s, start)
		v = s[start:end]
	}
	switch {
	case v == "":
		return 0, 0, false
	case nextLine && (v == "-" || v[len(v)-1] == ':'):
		return 0, 0, false // a nested YAML list or map
	case s[i] == '=' && op > i+1 && op < len(s) && isBlank(s[op]):
		return 0, 0, false // a comparison or an arrow function in code
	case s[op-1] == '=' && op < len(s) && isBlank(s[op]) && callRe.MatchString(v):
		return 0, 0, false
	}
	if e := expressionEnd(s, start, end); e >= 0 {
		return start, e, true
	}
	return start, end, secretValue(class, v)
}

// maskAssignments masks the value of every secret-named assignment in s. One
// pass: each delimiter looks back over a bounded name and forward over the
// value it masks (and so skips), or over a bounded part of one it rejects. It is a scan, not a regex, because the decision needs both
// the words of the name and the value, and a pair it rejects must not consume
// a pair inside its value (`note: password=x`).
func maskAssignments(s string) string {
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '=' && s[i] != ':' {
			continue
		}
		start, end, ok := secretAssignment(s, i)
		if !ok {
			continue
		}
		b.WriteString(s[last:start])
		b.WriteString(assignMarker)
		last = end
		i = end - 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// maskMember applies the assignment rule to a decoded JSON member, whose name
// and value are not adjacent text. v has been through String already.
func maskMember(name, v string) string {
	class := classifyName(name)
	if class == nameAuthHeader {
		const header = "Authorization: "
		v = strings.TrimPrefix(authHeaderRule.apply(header+v), header)
	}
	if secretValue(class, v) {
		return assignMarker
	}
	return v
}
