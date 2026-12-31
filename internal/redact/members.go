package redact

import (
	"regexp"
	"strings"
)

// Tool input is structured: the secret in {"password":"hunter2"} is a string
// with nothing secret about it but the name of its member, which String never
// sees. ToolInput knows that name, so it masks by it. It masks strings only: a
// number, true, false or null under a secret name is structure to the text
// rules too (jsonNonStringRe).

// bareNameRe matches the names patternRules masks in text in any letter case,
// which isSecretName reads as camelCase words (PassWord, APIkey).
var bareNameRe = regexp.MustCompile(`^(?i:api[_-]?key|secret|token|password)$`)

// authSchemeRe matches the scheme word of an Authorization value that a
// credential follows. A closed list: a first word that is no known scheme may
// be part of the secret.
var authSchemeRe = regexp.MustCompile(`^(?i:bearer|basic|token|digest|negotiate)[ \t]+`)

// keptValueRe matches a value that holds no secret: one complete marker, or one
// complete ${…} reference (${run.credentials.jira}, ${LOOMCYCLE_X}), which a
// definition is written with. A conversation is rebuilt from the stored call, so
// a masked reference would be copied into the next definition. A reference with
// a :-fallback is not one: the fallback may be a literal secret.
var keptValueRe = regexp.MustCompile(`^(?:\[redacted(?:[:-][A-Za-z0-9_-]+)?\]|\$\{[A-Za-z_][A-Za-z0-9_.-]{0,159}\})$`)

// memberDescriptorWords, as a member name's last word, say that the value is
// about a secret, like descriptorWords. They are apart from those because the
// text rules mask such names today and must not mask less.
//
//   - arn: names a stored secret (secret_arn)
//   - field, selector: where a secret goes on a page (password_selector)
//   - policy: rules for a secret (password_policy)
//   - symbol, address: a crypto token's public ticker and contract
//
// Not here: id, which some systems use for a real secret (VAULT_SECRET_ID; the
// shared list has it already), and auth, which often ends a credential's name.
var memberDescriptorWords = wordSet("arn field selector policy symbol address")

// memberMask returns how to mask a string held by a member called name, nil
// when the name says nothing.
func memberMask(name string) func(string) string {
	if strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Proxy-Authorization") {
		return maskAuthorization
	}
	// Read as maskLongNames reads a name before a separator, so that
	// $skiptoken and @odata.deltaToken are the cursors they are there.
	word, _ := nameBefore(name, len(name))
	if bareNameRe.MatchString(word) {
		return maskWhole
	}
	if !isSecretName(word) {
		return nil
	}
	if words := nameWords(word); memberDescriptorWords[words[len(words)-1]] {
		return nil
	}
	return maskWhole
}

// maskWhole masks s unless it holds no secret: it is empty, masked already, or
// one complete reference.
func maskWhole(s string) string {
	if s == "" || keptValueRe.MatchString(s) || credRefRe.MatchString(s) {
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
