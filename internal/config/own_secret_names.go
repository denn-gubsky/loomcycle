package config

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// scannedSecretEnvs holds the own-secret names that the layer scan gives
// earlier than principalBearerEnvs gets them (denyDeclaredPrincipalBearers):
// those read only from a layer's stubbed or expanded text or from the merge, and the client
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
// parses (expandLayer). The merge of the layers is read too, since it can
// declare a name that no layer does alone: a later layer can change a map or a
// scalar that an earlier one reuses through an anchor, and it folds a repeated
// key that a layer's own decode refuses. The expanded layers and their merge
// are read again until they give no new name, since each new name leaves one
// more reference as written; the last read is then of what the load decodes.
//
// A layer that does not read or parse is skipped: the load fails on it. A name
// stays denied even when the load fails: the sets only ever widen. The warnings
// name the references that stay as written for it, at most two lines a layer.
func denyDeclaredPrincipalBearers(layers []Layer) (warnings []string) {
	read := make([]Layer, 0, len(layers))
	for _, l := range layers {
		if l.Data == nil {
			b, err := os.ReadFile(l.Name)
			if err != nil {
				continue
			}
			l.Data = b
		}
		read = append(read, l)
	}
	for _, l := range read {
		for _, name := range ownSecretNamesIn(string(l.Data)).early {
			if !HasEnvRef(name) {
				principalBearerEnvs.add(name)
			}
		}
	}
	for _, l := range read {
		stubbed, restore := stubEnvRefs(string(l.Data), nil)
		ownSecretNamesIn(stubbed).addLate(func(name string) bool { return restore.Replace(name) == name })
	}
	for found := true; found; {
		texts := []string{mergedText(read)}
		for _, l := range read {
			texts = append(texts, expandLayer(string(l.Data)))
		}
		found = false
		for _, text := range texts {
			// Only an expandable name matters here, and a value that is not
			// one must not be kept: it may be a secret.
			if ownSecretNamesIn(text).addLate(ExpandEnvAllowed) {
				found = true
			}
		}
	}
	for _, l := range read {
		warnings = append(warnings, keptRefsWarnings(l.Name, expandLayer(string(l.Data)))...)
	}
	return warnings
}

// mergedText is the text the load decodes for a stack of layers, or "" when
// they do not merge, which the load then reports.
func mergedText(layers []Layer) string {
	merged, _, err := mergeLayers(layers)
	if err != nil {
		return ""
	}
	out, err := yaml.Marshal(merged)
	if err != nil {
		return ""
	}
	return string(out)
}

// maxKeptNames bounds the names one line of keptRefsWarnings lists.
const maxKeptNames = 10

// settingsReadFromEnv are the yaml settings that the load fills from a built-in
// name's variable itself, over what the yaml says (applyEnvStorage, applyEnvSQLMem). A
// reference to that variable there is a line to remove.
var settingsReadFromEnv = map[string]string{
	"storage.pg_dsn":        "LOOMCYCLE_PG_DSN",
	"storage.pg_direct_dsn": "LOOMCYCLE_PG_DIRECT_DSN",
	"storage.sqlmem_pg_dsn": "LOOMCYCLE_SQLMEM_PG_DSN",
}

// keptRefsWarnings says which references in a layer's expanded text stay as
// written because the variable holds one of loomcycle's own secrets, and what
// to do: one line for the settings that loomcycle fills from the variable
// itself, and one for the others, which hold the text and not the value. It
// gives names only. It reads values and keys, not comments, and not the prompts
// (isPromptText), where the text is what the model is meant to see.
func keptRefsWarnings(layer, expanded string) (warnings []string) {
	var doc yaml.Node
	if yaml.Unmarshal([]byte(expanded), &doc) != nil {
		return nil // the load fails on it
	}
	seen := map[string]bool{}
	var refs, fromEnv, fromEnvNames []string
	var walk func(n *yaml.Node, path []string)
	walk = func(n *yaml.Node, path []string) {
		switch n.Kind {
		case yaml.ScalarNode:
			setting := strings.Join(path, ".")
			if env, ok := settingsReadFromEnv[setting]; ok && strings.TrimSpace(n.Value) == "${"+env+"}" {
				fromEnv, fromEnvNames = append(fromEnv, setting), append(fromEnvNames, env)
				return
			}
			if isPromptText(path) {
				return
			}
			for _, m := range envVarRe.FindAllStringSubmatch(n.Value, -1) {
				if envNameDenied(m[1]) && !seen[m[1]] {
					seen[m[1]] = true
					refs = append(refs, m[0])
				}
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				walk(n.Content[i], nil)
				walk(n.Content[i+1], append(path[:len(path):len(path)], n.Content[i].Value))
			}
		default:
			for _, c := range n.Content {
				walk(c, nil)
			}
		}
	}
	for _, root := range doc.Content {
		walk(root, nil)
	}
	if len(fromEnv) > 0 {
		are, them, lines := "is", "it", "line"
		if len(fromEnv) > 1 {
			are, them, lines = "are", "them", "lines"
		}
		warnings = append(warnings, fmt.Sprintf("config layer %s: %s %s not needed: loomcycle reads %s from the environment itself and never expands %s in yaml. Remove the %s",
			layer, strings.Join(fromEnv, ", "), are, strings.Join(fromEnvNames, ", "), them, lines))
	}
	if len(refs) > 0 {
		list, stay := strings.Join(refs[:min(len(refs), maxKeptNames)], ", "), "stays as written: it names"
		if len(refs) > 1 {
			stay = "stay as written: each names"
		}
		if more := len(refs) - maxKeptNames; more > 0 {
			list += fmt.Sprintf(" and %d more", more)
		}
		warnings = append(warnings, fmt.Sprintf("config layer %s: %s %s a variable that holds one of loomcycle's own secrets, which is never "+
			"expanded, so the setting holds this text and not the value. Give the setting a variable of its own", layer, list, stay))
	}
	return warnings
}

// isPromptText reports the settings whose text goes to the model as it is: an
// agent's system_prompt and a skill's body.
func isPromptText(path []string) bool {
	return len(path) == 3 && (path[0] == "agents" && path[2] == "system_prompt" || path[0] == "skills" && path[2] == "body")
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
