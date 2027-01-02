package config

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// scannedSecretEnvs holds the own-secret names that the layer scan gives
// earlier than principalBearerEnvs gets them (denyDeclaredPrincipalBearers):
// those read only from a layer's stubbed or expanded text, and the client
// secrets, which their resolvers register while the config is checked. They are denied wherever
// principalBearerEnvs' names are, and it is a set of its own for the yaml
// settings that refuse a denied name at load: those were checked before such a
// name was known, so they warn about it, and a config that loaded still does.
// Process-wide and add-only as principalBearerEnvs is, for the same reason.
var scannedSecretEnvs = &envNameSet{m: map[string]bool{}}

// onlyLateSecret reports a name denied only for being in scannedSecretEnvs or
// forwardAuthSecretEnvs. A yaml setting that refuses a denied name at load was
// checked before such a name was known, so it warns about this one instead: the
// setting is refused where it is used, and a config that loaded still does.
func onlyLateSecret(name string) bool {
	return envNameDenied(name) && !builtinOrBearer(name)
}

// builtinOrBearer reports a name that is denied without the two late sets.
func builtinOrBearer(name string) bool {
	return expandDenyNames[name] || principalBearerEnvs.has(name)
}

// lateSecretKind says what an onlyLateSecret name holds, for a warning.
func lateSecretKind(name string) string {
	if forwardAuthSecretEnvs.has(name) {
		return "the secret of a forward-auth-hmac gate"
	}
	return "a variable that holds one of loomcycle's own secrets"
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
// block that is itself a reference. The expanded text is the one the load
// parses (expandLayer), and is read again until it gives no new name, since
// each new name leaves one more reference as written.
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
		for _, name := range ownSecretNamesIn(l.raw).early {
			if !HasEnvRef(name) {
				principalBearerEnvs.add(name)
			}
		}
	}
	for _, l := range texts {
		stubbed, restore := stubEnvRefs(l.raw, nil)
		ownSecretNamesIn(stubbed).addLate(func(name string) bool { return restore.Replace(name) == name })
	}
	for found := true; found; {
		found = false
		for _, l := range texts {
			// Only an expandable name matters here, and a value that is not
			// one must not be kept: it may be a secret.
			if ownSecretNamesIn(expandLayer(l.raw)).addLate(ExpandEnvAllowed) {
				found = true
			}
		}
	}
	for _, l := range texts {
		if stubbed, _ := stubEnvRefs(l.raw, nil); !parsesAsYAML(stubbed) && !parsesAsYAML(expandLayer(l.raw)) {
			warnings = append(warnings, fmt.Sprintf("config layer %s: the names of loomcycle's own secrets declared in it could not be read "+
				"before its ${...} references were expanded; write it so that it is valid yaml with each reference taken as a plain word", l.name))
		}
	}
	return warnings
}

// ownSecretNames are the variable names a layer's text declares as holding one
// of loomcycle's own secrets, by the set they belong to.
type ownSecretNames struct {
	early       []string // principalBearerEnvs, when read from the text as written
	late        []string // registered before by their resolvers alone
	forwardAuth []string // forwardAuthSecretEnvs, however they were read
}

// addLate registers the names keep accepts, without the space about them that
// the resolvers take off: a forward-auth gate's in its own set, the others in
// scannedSecretEnvs. A built-in name or a bearer stays only what it is. It
// reports whether it added any.
func (o ownSecretNames) addLate(keep func(name string) bool) (added bool) {
	for _, group := range []struct {
		names []string
		to    *envNameSet
	}{{o.forwardAuth, forwardAuthSecretEnvs}, {o.early, scannedSecretEnvs}, {o.late, scannedSecretEnvs}} {
		for _, name := range group.names {
			if name = strings.TrimSpace(name); name != "" && keep(name) && !group.to.has(name) && !builtinOrBearer(name) {
				group.to.add(name)
				added = true
			}
		}
	}
	return added
}

// ownSecretNamesIn reads every setting whose resolver registers the name it
// holds (a test holds the two together). A partial decode still yields the
// names it reached.
func ownSecretNamesIn(text string) (out ownSecretNames) {
	var doc struct {
		Principals map[string]struct {
			TokenEnv string `yaml:"token_env"`
		} `yaml:"principals"`
		Auth struct {
			Gates map[string]struct {
				// An external gate's HMAC secret (RFC FA P4) is a credential
				// that verifies identities.
				HMACSecretEnv   string `yaml:"hmac_secret_env"`
				ClientSecretEnv string `yaml:"client_secret_env"`
				// A forward-auth-hmac gate's secret, which its proxy signs
				// identities with.
				SecretEnv string `yaml:"secret_env"`
			} `yaml:"gates"`
			Clients map[string]struct {
				SecretEnv         string `yaml:"secret_env"`
				PreviousSecretEnv string `yaml:"previous_secret_env"`
			} `yaml:"clients"`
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
	add := func(to *[]string, name string) {
		if name != "" {
			*to = append(*to, name)
		}
	}
	for _, p := range doc.Principals {
		add(&out.early, p.TokenEnv)
	}
	add(&out.early, doc.Auth.Guard.Alarm.Email.PasswordEnv)
	for _, g := range doc.Auth.Gates {
		add(&out.early, g.HMACSecretEnv)
		add(&out.late, g.ClientSecretEnv)
		add(&out.forwardAuth, g.SecretEnv)
	}
	for _, c := range doc.Auth.Clients {
		add(&out.late, c.SecretEnv)
		add(&out.late, c.PreviousSecretEnv)
	}
	return out
}
