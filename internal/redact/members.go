package redact

import (
	"regexp"
	"strings"
)

// Tool input is structured: the secret in {"password":"hunter2"} is a string
// with nothing secret about it but the name of its member, which String never
// sees. The JSON walk knows that name, so it masks by it. It masks strings
// only: a number, true, false or null under a secret name is structure to the
// text rules too (jsonNonStringRe).

// bareNameRe matches the names patternRules masks in text in any letter case,
// which isSecretName reads as camelCase words (PassWord, APIkey).
var bareNameRe = regexp.MustCompile(`^(?i:api[_-]?key|secret|token|password)$`)

// authSchemeRe matches the scheme word of an Authorization value that a
// credential follows. A closed list: a first word that is no known scheme may
// be part of the secret.
var authSchemeRe = regexp.MustCompile(`^(?i:bearer|basic|token|digest|negotiate)[ \t]+`)

// maskedRe matches a value that is masked already: one complete marker, or the
// **** the library read writes for a configured header or env value (with its
// scheme word), which tells an editor that the value was withheld.
var maskedRe = regexp.MustCompile(`^(?:\[redacted(?:[:-][A-Za-z0-9_-]+)?\]|(?:[A-Za-z-]+ )?\*{4})$`)

// memberMask returns how to mask a string held by a member called name, nil
// when the name says nothing. Names are a heuristic, so they follow the
// pattern tier's switch.
func (r *Redactor) memberMask(name string) func(string) string {
	if len(r.patterns) == 0 {
		return nil
	}
	if strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Proxy-Authorization") {
		return maskAuthorization
	}
	// Read as maskLongNames reads a name before a separator, so that
	// $skiptoken and @odata.deltaToken are the cursors they are there.
	if word, _ := nameBefore(name, len(name)); isSecretName(word) || bareNameRe.MatchString(word) {
		return maskWhole
	}
	return nil
}

// maskWhole masks s unless it holds no secret: it is empty, masked already, or
// one complete credential reference.
func maskWhole(s string) string {
	if s == "" || maskedRe.MatchString(s) || credRefRe.MatchString(s) {
		return s
	}
	return "[redacted]"
}

// maskAuthorization masks the credential of an Authorization value and keeps
// its scheme.
func maskAuthorization(s string) string {
	scheme := authSchemeRe.FindString(s)
	if scheme == "" || scheme == s {
		return maskWhole(s)
	}
	return scheme + maskWhole(s[len(scheme):])
}
