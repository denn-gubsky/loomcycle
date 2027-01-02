package config

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// scannedSecretEnvs holds the own-secret names that only a layer's stubbed or
// expanded text gave (denyDeclaredPrincipalBearers). They are denied wherever
// principalBearerEnvs' names are, and it is a set of its own for the yaml
// settings that refuse a denied name at load: those were checked before such a
// name was known, so they warn about it, and a config that loaded still does.
// Process-wide and add-only as principalBearerEnvs is, for the same reason.
var scannedSecretEnvs = &envNameSet{m: map[string]bool{}}

// onlyScannedSecret reports a name denied for being in scannedSecretEnvs and
// for nothing else.
func onlyScannedSecret(name string) bool {
	return scannedSecretEnvs.has(name) && !expandDenyNames[name] && !principalBearerEnvs.has(name)
}

// declaredSecretEnv reports a name denied because a config declares it, not
// because it is one of the built-in names.
func declaredSecretEnv(name string) bool {
	return envNameDenied(name) && !expandDenyNames[name]
}

// stubEnvRefs replaces each ${NAME} that expandEnv would look at, and that pick
// accepts (nil accepts all), with a word of letters and digits, so the text
// parses as yaml wherever a plain value would. A ${NAME} left in place does
// not: inside a flow map its brace opens another map. One name gets one word
// throughout, so an anchor and its alias still agree and two keys stay two.
// restore puts the references back into a parsed value.
func stubEnvRefs(s string, pick func(name string) bool) (stubbed string, restore *strings.Replacer) {
	prefix := "envref"
	for strings.Contains(s, prefix) {
		prefix += "x"
	}
	words := map[string]string{}
	var pairs []string
	stubbed = envVarRe.ReplaceAllStringFunc(s, func(ref string) string {
		if pick != nil && !pick(ref[2:len(ref)-1]) {
			return ref
		}
		w, ok := words[ref]
		if !ok {
			// The closing letter keeps word 1 from being the start of word 10.
			w = fmt.Sprintf("%s%de", prefix, len(words))
			words[ref] = w
			pairs = append(pairs, w, ref)
		}
		return w
	})
	return stubbed, strings.NewReplacer(pairs...)
}

// expandLayer is expandEnv for a whole layer. A reference kept as written
// because its name holds a declared secret can be text that is not valid yaml
// where it stands (`{ token: ${NAME} }`). Only when the layer does not parse
// for that reason, it is parsed with those references stubbed and written out
// again with them quoted.
func expandLayer(raw string) string {
	expanded := expandEnv(raw)
	stubbed, restore := stubEnvRefs(raw, declaredSecretEnv)
	if stubbed == raw || parsesAsYAML(expanded) {
		return expanded
	}
	var doc yaml.Node
	if yaml.Unmarshal([]byte(expandEnv(stubbed)), &doc) != nil {
		return expanded // the caller's own parse reports it
	}
	restoreScalars(&doc, restore)
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return expanded
	}
	return string(out)
}

func restoreScalars(n *yaml.Node, restore *strings.Replacer) {
	if n.Kind == yaml.ScalarNode {
		n.Value = restore.Replace(n.Value)
	}
	for _, c := range n.Content {
		restoreScalars(c, restore)
	}
}

func parsesAsYAML(text string) bool {
	var doc yaml.Node
	return yaml.Unmarshal([]byte(text), &doc) == nil
}

// denyDeclaredPrincipalBearers registers the variable names that the layers
// declare as holding one of loomcycle's own secrets (ownSecretNamesIn), so that
// no ${...} expands them. It must run before any layer is expanded: expansion
// happens on the text, long before validate resolves the principals and the
// gates. All layers are scanned first, because a name declared in a later layer
// must be known to an earlier layer's text.
//
// Each layer is read three ways: as written; with its references stubbed, for a
// layer that is valid yaml only once expanded; and expanded, for a name or a
// block that is itself a reference. The expanded text is read again until it
// gives no new name, since each new name leaves one more reference as written.
//
// A layer that cannot be read is skipped: the load reports it. So is one that
// parses in no form, with a warning for the case that the load goes on. A name
// stays denied even when the load fails: the sets only ever widen.
func denyDeclaredPrincipalBearers(layers []Layer) (warnings []string) {
	type layerText struct{ name, raw string }
	var texts []layerText
	for _, l := range layers {
		raw := l.Data
		if raw == nil {
			b, err := os.ReadFile(l.Name)
			if err != nil {
				continue
			}
			raw = b
		}
		texts = append(texts, layerText{l.Name, string(raw)})
	}
	for _, l := range texts {
		for _, name := range ownSecretNamesIn(l.raw) {
			if !HasEnvRef(name) {
				principalBearerEnvs.add(name)
			}
		}
	}
	for _, l := range texts {
		stubbed, restore := stubEnvRefs(l.raw, nil)
		for _, name := range ownSecretNamesIn(stubbed) {
			if restore.Replace(name) == name && !envNameDenied(name) {
				scannedSecretEnvs.add(name)
			}
		}
	}
	for found := true; found; {
		found = false
		for _, l := range texts {
			for _, name := range ownSecretNamesIn(expandEnv(l.raw)) {
				// Only an expandable name matters here, and a value that is
				// not one must not be kept: it may be a secret.
				if ExpandEnvAllowed(name) && !envNameDenied(name) {
					scannedSecretEnvs.add(name)
					found = true
				}
			}
		}
	}
	for _, l := range texts {
		if stubbed, _ := stubEnvRefs(l.raw, nil); !parsesAsYAML(stubbed) && !parsesAsYAML(expandEnv(l.raw)) {
			warnings = append(warnings, fmt.Sprintf("config layer %s: the names of loomcycle's own secrets declared in it could not be read "+
				"before its ${...} references were expanded; write it so that it is valid yaml with each reference taken as a plain word", l.name))
		}
	}
	return warnings
}

// ownSecretNamesIn returns the variable names a layer's text declares as
// holding one of loomcycle's own secrets. A partial decode still yields the
// names it reached.
func ownSecretNamesIn(text string) []string {
	var doc struct {
		Principals map[string]struct {
			TokenEnv string `yaml:"token_env"`
		} `yaml:"principals"`
		// An external gate's HMAC secret (RFC FA P4) is a credential
		// that verifies identities: denied from expansion the same way.
		Auth struct {
			Gates map[string]struct {
				HMACSecretEnv string `yaml:"hmac_secret_env"`
			} `yaml:"gates"`
			// The alarm email's password, which no server but the mail
			// server may see.
			Guard struct {
				Alarm struct {
					Email struct {
						PasswordEnv string `yaml:"password_env"`
					} `yaml:"email"`
				} `yaml:"alarm"`
			} `yaml:"guard"`
		} `yaml:"auth"`
	}
	_ = yaml.Unmarshal([]byte(text), &doc)
	var names []string
	add := func(name string) {
		if name != "" {
			names = append(names, name)
		}
	}
	for _, p := range doc.Principals {
		add(p.TokenEnv)
	}
	add(doc.Auth.Guard.Alarm.Email.PasswordEnv)
	for _, g := range doc.Auth.Gates {
		add(g.HMACSecretEnv)
	}
	return names
}
