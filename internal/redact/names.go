package redact

import (
	"regexp"
	"strings"
)

// The key=value rule in patternRules needs a word boundary on both sides of
// its key, and _ is a word character, so it misses OPENAI_API_KEY=,
// DB_PASSWORD= and client_secret=. maskLongNames applies the same separators
// and the same value class to those names. What it does not do is judge the
// value (a complete $cred: reference aside): that is deliberate, since every
// exemption for a value is a way around the rule.

// maxNameLen bounds the walk back over a name, which keeps the scan linear.
const maxNameLen = 128

// jsonNonStringRe matches a JSON value that is no string. After a quoted name
// it is structure ("client_secret":{"type":…), and masking it would break the
// document.
var jsonNonStringRe = regexp.MustCompile(`^(?:\{|(?:true|false|null|-?[0-9][0-9.eE+-]{0,30})(?:[\s,}\]]|$))`)

// credRefRe matches a value that is one complete credential reference, which
// names a stored credential and holds none.
var credRefRe = regexp.MustCompile(`^\$cred:[A-Za-z0-9_-]{1,128}$`)

// maskLongNames masks the value of each pair whose name isSecretName. It
// looks at each : and = and takes the name before it and the value after it.
// A scan, because the same thing as a regex doubles the cost of redaction. A
// pair it skips costs a bounded look around the separator, so it is linear.
func maskLongNames(s string) string {
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); i++ {
		if s[i] != ':' && s[i] != '=' {
			continue
		}
		name, quoted := nameBefore(s, i)
		if !isSecretName(name) {
			continue
		}
		for n := 0; n < 2 && i+1 < len(s) && (s[i+1] == '=' || s[i+1] == '>'); n++ {
			i++ // := == =>
		}
		start := valueAfter(s, i+1)
		if start == len(s) || s[start] == '&' || // an empty URL parameter (access_token=&page=2)
			quoted && jsonNonStringRe.MatchString(s[start:min(len(s), start+40)]) {
			continue
		}
		end := len(s)
		if n := strings.IndexAny(s[start:], " \t\r\n\f\v\"',}[]\\"); n >= 0 {
			end = start + n
		}
		if end == start || credRefRe.MatchString(s[start:end]) {
			continue
		}
		b.WriteString(s[last:start])
		b.WriteString("[redacted]")
		last = end
		i = end - 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func isBlank(c byte) bool { return c == ' ' || c == '\t' }

// nameBefore returns the name that ends before the separator at s[i], past
// blanks and a closing quote, and whether there was a quote.
func nameBefore(s string, i int) (name string, quoted bool) {
	for i > 0 && isBlank(s[i-1]) {
		i--
	}
	if i > 0 && (s[i-1] == '"' || s[i-1] == '\'') {
		quoted = true
		i--
	}
	end := i
	for i > 0 && end-i < maxNameLen {
		c := s[i-1]
		if c != '_' && c != '-' && (c < '0' || c > '9') && (c|0x20 < 'a' || c|0x20 > 'z') {
			break
		}
		i--
	}
	return s[i:end], quoted
}

// valueAfter returns where the value after a separator starts: past blanks, or
// a line break when the next line is indented (YAML), and an opening quote. A
// fence tag starts its line, so an indented value is never one.
func valueAfter(s string, i int) int {
	for i < len(s) && isBlank(s[i]) {
		i++
	}
	j := i
	if j < len(s) && s[j] == '\r' {
		j++
	}
	if j+1 < len(s) && s[j] == '\n' && isBlank(s[j+1]) {
		for i = j + 1; i < len(s) && isBlank(s[i]); i++ {
		}
	}
	if i < len(s) && (s[i] == '"' || s[i] == '\'') {
		i++
	}
	return i
}

func wordSet(words string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(words) {
		m[w] = true
	}
	return m
}

var (
	// secretKeyWords make a following "key" a secret: api_key, privateKey. Any
	// other key (primary_key, cache_key) is an identifier.
	secretKeyWords = wordSet("api secret access private signing encryption master")

	// cursorWords make a following "token" a count or a place in a list, also
	// in one word ($skiptoken). A client must read a cursor to ask for the
	// next page, and the outbound redact plugin runs over what the model reads.
	cursorWords = wordSet("max min page next continuation sync delta skip pagination cursor resume")

	// descriptorWords, as a name's last word, say that the value is about a
	// secret: token_count, client_secret_env, password_hint_shown.
	descriptorWords = wordSet("count env type url uri endpoint file path name id hint shown enabled in at usage limit limits budget suffix")
)

// isSecretName reports whether a word of name says its value is a secret:
// password, passwd, passphrase, secret or token, alone or at the end of a
// joined word (PGPASSWORD, authtoken); pwd after another word (PWD is the
// working directory); key after one of secretKeyWords.
func isSecretName(name string) bool {
	words := nameWords(name)
	if len(words) == 0 || descriptorWords[words[len(words)-1]] {
		return false
	}
	prev := ""
	for _, w := range words {
		switch {
		case w == "key" && secretKeyWords[prev],
			w == "pwd" && prev != "",
			w == "token" && !cursorWords[prev],
			w != "token" && strings.HasSuffix(w, "token") && !cursorWords[strings.TrimSuffix(w, "token")],
			strings.HasSuffix(w, "secret"), strings.HasSuffix(w, "password"),
			strings.HasSuffix(w, "passwd"), strings.HasSuffix(w, "passphrase"),
			strings.HasSuffix(w, "apikey"):
			return true
		}
		prev = w
	}
	return false
}

// nameWords splits a name at _ and - and where camelCase begins a word, in
// lower case and without trailing digits.
func nameWords(name string) []string {
	upper := func(i int) bool { return 'A' <= name[i] && name[i] <= 'Z' }
	lower := func(i int) bool { return 'a' <= name[i] && name[i] <= 'z' }
	var words []string
	start := 0
	flush := func(end int) {
		if w := strings.TrimRight(name[start:end], "0123456789"); w != "" {
			words = append(words, strings.ToLower(w))
		}
	}
	for i := 0; i < len(name); i++ {
		switch {
		case name[i] == '_' || name[i] == '-':
			flush(i)
			start = i + 1
		case i > start && upper(i) && (!upper(i-1) || i+1 < len(name) && lower(i+1)):
			flush(i) // accessToken, APIKey
			start = i
		}
	}
	flush(len(name))
	return words
}
