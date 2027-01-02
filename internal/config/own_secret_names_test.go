package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The names these tests declare. Each holds "secret" while a test runs, and is
// unknown to the process before and after it.
const (
	ownPrincipal = "LOOMCYCLE_SCANTEST_PRINCIPAL"
	ownGate      = "LOOMCYCLE_SCANTEST_GATE"
	ownMail      = "LOOMCYCLE_SCANTEST_MAIL"
)

func forgetOwnSecret(t *testing.T, names ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, n := range names {
			principalBearerEnvs.remove(n)
			scannedSecretEnvs.remove(n)
			forwardAuthSecretEnvs.remove(n)
		}
	})
}

// loadsKeeping loads the files twice and wants every one of headers to be the
// text written for it, on the first load as on the second.
func loadsKeeping(t *testing.T, paths []string, headers map[string]string) *Config {
	t.Helper()
	var first *Config
	for i := 1; i <= 2; i++ {
		cfg, err := Load(paths...)
		if err != nil {
			t.Fatalf("load #%d: %v", i, err)
		}
		if first == nil {
			first = cfg
		}
		for h, want := range headers {
			if got := cfg.MCPServers["peer"].Headers[h]; got != want {
				t.Errorf("load #%d: header %s = %q, want %q", i, h, got, want)
			}
		}
	}
	return first
}

// flowRef is valid YAML only once its reference is expanded.
const flowRef = "mcp_servers:\n  other: { transport: http, url: ${LOOMCYCLE_SCANTEST_URL} }\n"

const scanPrincipal = "principals:\n  p: { tenant: acme, subject: p, scopes: [runs:read], token_env: " + ownPrincipal + " }\n"

// proxyGate is a forward-auth-hmac gate with that secret_env.
func proxyGate(env string) string {
	return "auth: { gates: { proxy: { " + strings.Replace(gateBases["hmac"], "LOOMCYCLE_GATE_PROXY_SECRET", "\""+env+"\"", 1) + " } } }\n"
}

func peerHeaders(headers string) string {
	return "mcp_servers:\n  peer: { transport: http, url: \"https://peer.example/mcp\", headers: " + headers + " }\n"
}

// A name that holds one of loomcycle's own secrets stays as written from the
// first load on, in every layer, whatever else the declaring layer's text holds.
func TestLoad_OwnSecretNamesAreKnownBeforeExpansion(t *testing.T) {
	const quoted = `{ A: "Bearer ${` + ownPrincipal + `}" }`
	kept := map[string]string{"A": "Bearer ${" + ownPrincipal + "}"}
	for name, tc := range map[string]struct {
		layers []string
		want   map[string]string
	}{
		"one file": {
			[]string{yamlDefaults + scanPrincipal + flowRef + strings.TrimPrefix(peerHeaders(quoted), "mcp_servers:\n")}, kept},
		"declared in the first layer": {
			[]string{yamlDefaults + scanPrincipal + flowRef, peerHeaders(quoted)}, kept},
		"declared in the last layer": {
			[]string{yamlDefaults + peerHeaders(quoted), scanPrincipal + flowRef}, kept},
		"the name is itself a reference": {
			[]string{yamlDefaults + strings.Replace(scanPrincipal, ownPrincipal, "${LOOMCYCLE_SCANTEST_NAME}", 1) + peerHeaders(quoted)}, kept},
		"part of the name is a reference": {
			[]string{yamlDefaults + strings.Replace(scanPrincipal, ownPrincipal, "LOOMCYCLE_${LOOMCYCLE_SCANTEST_PART}", 1), peerHeaders(quoted)}, kept},
		"the whole block is a reference": {
			[]string{yamlDefaults + "principals: ${LOOMCYCLE_SCANTEST_BLOCK}\n" + peerHeaders(quoted)}, kept},
		"the kept reference is unquoted in a flow map": {
			[]string{yamlDefaults + scanPrincipal + peerHeaders("{ A: ${"+ownPrincipal+"}, B: ${LOOMCYCLE_SCANTEST_URL} }")},
			map[string]string{"A": "${" + ownPrincipal + "}", "B": "https://other.example/mcp"}},
		"a kept reference beside a name that is a reference": {
			[]string{yamlDefaults + scanPrincipal +
				"  q: { tenant: acme, subject: q, scopes: [], token_env: ${LOOMCYCLE_SCANTEST_NAME2} }\n" +
				peerHeaders("{ A: ${"+ownPrincipal+"}, B: \"${"+ownGate+"}\" }")},
			map[string]string{"A": "${" + ownPrincipal + "}", "B": "${" + ownGate + "}"}},
		"a forward-auth gate beside a reference in a flow map": {
			[]string{yamlDefaults + scanPrincipal + flowRef + proxyGate(ownGate), peerHeaders("{ B: \"${" + ownGate + "}\" }")},
			map[string]string{"B": "${" + ownGate + "}"}},
		"a forward-auth gate whose secret_env is a reference": {
			[]string{yamlDefaults + scanPrincipal + proxyGate("${LOOMCYCLE_SCANTEST_NAME2}"), peerHeaders("{ B: ${" + ownGate + "} }")},
			map[string]string{"B": "${" + ownGate + "}"}},
		"a layer that repeats a top-level key": {
			[]string{yamlDefaults + peerHeaders(quoted), scanPrincipal + "provider_priority: [openai]\nprovider_priority: [anthropic]\n"}, kept},
		"a layer that repeats a principal": {
			[]string{yamlDefaults + peerHeaders(quoted) + "principals: { q: { tenant: acme, subject: q, scopes: [], token_env: " + ownGate + " } }\n",
				scanPrincipal + "  p: { tenant: acme }\n"}, kept},
		"a later layer changes an anchored map": {
			[]string{yamlDefaults + peerHeaders(quoted) + "x-common: &c { tenant: acme, scopes: [runs:read], token_env: LOOMCYCLE_SCANTEST_NONE }\n" +
				"principals: { p: { <<: *c, subject: p } }\n", "x-common: { token_env: " + ownPrincipal + " }\n"}, kept},
		"a later layer redefines an anchored name": {
			[]string{yamlDefaults + peerHeaders(quoted) + "x-tok: &c LOOMCYCLE_SCANTEST_NONE\n" +
				"principals: { p: { tenant: acme, subject: p, scopes: [], token_env: *c } }\n", "x-tok: &c " + ownPrincipal + "\n"}, kept},
		"the same, in a later layer": {
			[]string{yamlDefaults + scanPrincipal, peerHeaders("{ A: ${" + ownPrincipal + "} }")},
			map[string]string{"A": "${" + ownPrincipal + "}"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(ownPrincipal, "secret")
			t.Setenv("LOOMCYCLE_SCANTEST_URL", "https://other.example/mcp")
			t.Setenv("LOOMCYCLE_SCANTEST_NAME", ownPrincipal)
			t.Setenv("LOOMCYCLE_SCANTEST_PART", strings.TrimPrefix(ownPrincipal, "LOOMCYCLE_"))
			t.Setenv("LOOMCYCLE_SCANTEST_BLOCK", "{ p: { tenant: acme, subject: p, scopes: [], token_env: "+ownPrincipal+" } }")
			t.Setenv("LOOMCYCLE_SCANTEST_NAME2", ownGate)
			t.Setenv("LOOMCYCLE_SECRET_KEY", "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
			t.Setenv(ownGate, strings.Repeat("s", 40))
			forgetOwnSecret(t, ownPrincipal, ownGate, "LOOMCYCLE_SCANTEST_NONE")
			if got := expandEnv("${" + ownPrincipal + "}"); got != "secret" {
				t.Fatalf("precondition: the name expands to %q before any load knows it", got)
			}
			dir := t.TempDir()
			var paths []string
			for i, src := range tc.layers {
				paths = append(paths, writeYAML(t, dir, string(rune('a'+i))+".yaml", src))
			}
			cfg := loadsKeeping(t, paths, tc.want)
			if !warned(cfg, "as written: ", "${") {
				t.Errorf("no warning of a reference that stays as written in %q", cfg.Warnings)
			}
			if len(cfg.ResolvedPrincipals) == 0 {
				t.Error("resolved no principal")
			}
		})
	}
}

// Every setting whose resolver registers the variable it names is read before
// expansion. The number of registering calls is counted in the source, so a new
// one fails here until it has a row, and the row fails until the scan reads it.
func TestLoad_TheScanReadsEverySettingAResolverRegisters(t *testing.T) {
	const env = "LOOMCYCLE_SCANTEST_ANY"
	gate := func(base string) string {
		return "auth: { gates: { g: { " + strings.ReplaceAll(gateBases[base], gateSecretEnv, env) + " } } }\n"
	}
	client := "auth: { clients: { app: { kind: confidential, redirect_uris: ['https://app.example/cb'], "
	rows := []struct{ site, setting, src string }{
		{"principals.go", "token_env", strings.Replace(scanPrincipal, ownPrincipal, env, 1)},
		{"auth_oidc.go", "client_secret_env", gate("oidc")},
		{"auth_oauth.go", "client_secret_env", gate("oauth")},
		{"auth_edge.go", "secret_env", strings.ReplaceAll(gate("hmac"), "LOOMCYCLE_GATE_PROXY_SECRET", env)},
		{"auth_external.go", "hmac_secret_env", "auth: { gates: { g: { kind: external, issued_token: unrestricted, hmac_secret_env: " + env + ", identity_map: { tenant: acme } } } }\n"},
		{"auth_guard.go", "password_env", "auth: { guard: { alarm: { email: { host: smtp.example, from: a@b.example, to: [c@b.example], username: u, password_env: " + env + " } } } }\n"},
		{"auth_clients.go", "secret_env", client + "secret_env: " + env + " } } }\n"},
		{"auth_clients.go", "previous_secret_env", client + "secret_env: " + gateSecretEnv + ", previous_secret_env: " + env + " } } }\n"},
	}
	// own_secret_names.go is the scan itself.
	want := map[string]bool{"own_secret_names.go": true}
	for _, r := range rows {
		want[r.site] = true
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		calls := strings.Count(string(src), "Envs.add(")
		if want[f] != (calls > 0) || f != "own_secret_names.go" && calls > 1 {
			t.Errorf("%s registers own-secret names in %d places: give each setting a row here", f, calls)
		}
	}
	for _, r := range rows {
		t.Run(r.site+" "+r.setting, func(t *testing.T) {
			t.Setenv(env, gateSecret)
			t.Setenv(gateSecretEnv, strings.Repeat("j", 40))
			t.Setenv("LOOMCYCLE_SECRET_KEY", "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
			t.Setenv("LOOMCYCLE_PUBLIC_URL", "https://lc.example")
			forgetOwnSecret(t, env, gateSecretEnv)
			// A space about the name, which the resolvers of auth take off.
			src := strings.Replace(r.src, env, "'"+env+"'", 1)
			if r.setting != "token_env" {
				src = strings.Replace(r.src, env, "' "+env+" '", 1)
			}
			loadsKeeping(t, []string{writeYAML(t, t.TempDir(), "op.yaml", yamlDefaults+src+peerHeaders(`{ A: "${`+env+`}" }`))},
				map[string]string{"A": "${" + env + "}"})
			if !principalBearerEnvs.has(env) && !forwardAuthSecretEnvs.has(env) {
				t.Error("the resolver did not register the name: the row does not reach it")
			}
		})
	}
}

// Every own-secret setting the scan reads, through an embedded layer, a
// directory file and an operator file that compose lists with !append and
// !prepend.
func TestLoadLayers_OwnSecretNamesAcrossComposedLayers(t *testing.T) {
	for _, n := range []string{ownPrincipal, ownGate, ownMail} {
		t.Setenv(n, "secret")
	}
	t.Setenv("LOOMCYCLE_SCANTEST_URL", "https://other.example/mcp")
	t.Setenv("LOOMCYCLE_SCANTEST_PROVIDER", "openai")
	forgetOwnSecret(t, ownPrincipal, ownGate, ownMail)
	preset := Layer{Name: "preset", Embedded: true, Data: []byte(yamlDefaults + "provider_priority: [anthropic]\n" +
		peerHeaders(`{ A: "${`+ownPrincipal+`}", B: "${`+ownGate+`}", C: "${`+ownMail+`}" }`))}
	dir := t.TempDir()
	confd := Layer{Name: writeYAML(t, dir, "confd.yaml", flowRef+"provider_priority: !append [${LOOMCYCLE_SCANTEST_PROVIDER}]\n"+
		"auth:\n  guard: { alarm: { email: { password_env: "+ownMail+" } } }\n")}
	operator := Layer{Name: writeYAML(t, dir, "operator.yaml", scanPrincipal+"provider_priority: !prepend [${LOOMCYCLE_SCANTEST_UNSET}gemini]\n"+
		"auth:\n  gates: { ext: { hmac_secret_env: "+ownGate+" } }\n")}

	cfg, _, err := loadLayerTree([]Layer{preset, confd, operator})
	if err != nil {
		t.Fatal(err)
	}
	for h, n := range map[string]string{"A": ownPrincipal, "B": ownGate, "C": ownMail} {
		if got, want := cfg.MCPServers["peer"].Headers[h], "${"+n+"}"; got != want {
			t.Errorf("header %s = %q, want %q", h, got, want)
		}
	}
	if got := strings.Join(cfg.ProviderPriority, " "); got != "gemini anthropic openai" {
		t.Errorf("provider_priority = %q", got)
	}
}

// A setting that names such a variable and that the first load accepted still
// starts: it is warned about, and refused where it is used.
func TestLoad_ANewlyReadOwnSecretNameStopsNoConfig(t *testing.T) {
	t.Setenv(ownPrincipal, "secret")
	t.Setenv("LOOMCYCLE_SCANTEST_URL", "https://other.example/mcp")
	forgetOwnSecret(t, ownPrincipal)
	cfg := mustLoadYAML(t, yamlDefaults+scanPrincipal+flowRef+`
change_subscriptions:
  feed: { callback_url: "https://hooks.example/cb", secret_env: `+ownPrincipal+` }
document_sources:
  wiki: { config: { base_url: "https://wiki.example", api_key_env: `+ownPrincipal+` } }
`)
	for _, where := range []string{"change_subscriptions.feed: secret_env", "document_sources.wiki: config.api_key_env"} {
		if !warned(cfg, where, "own secrets") {
			t.Errorf("no warning for %s in %q", where, cfg.Warnings)
		}
	}
	if EnvNameCredentialSafe(ownPrincipal) {
		t.Error("the name may still be used as a credential source")
	}
}

// So does one that names a gate's variable in any of the settings that refuse a
// denied name, also when a later layer has given that gate another one.
func TestLoad_ALateOwnSecretNameStopsNoConfig(t *testing.T) {
	const old, older, live = "LOOMCYCLE_SCANTEST_OLD", "LOOMCYCLE_SCANTEST_OLDER", "LOOMCYCLE_SCANTEST_LIVE"
	t.Setenv(old, gateSecret)
	t.Setenv(live, gateSecret)
	t.Setenv("LOOMCYCLE_SECRET_KEY", "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
	t.Setenv("LOOMCYCLE_PUBLIC_URL", "https://lc.example")
	forgetOwnSecret(t, old, older, live)
	dir := t.TempDir()
	base := writeYAML(t, dir, "a.yaml", yamlDefaults+`
auth:
  gates:
    gh: { `+strings.Replace(gateBases["oauth"], gateSecretEnv, old, 1)+` }
    gh2: { `+strings.Replace(gateBases["oauth"], gateSecretEnv, older, 1)+` }
    proxy: { `+strings.Replace(gateBases["hmac"], "LOOMCYCLE_GATE_PROXY_SECRET", old, 1)+` }
mcp_servers:
  local: { transport: stdio, command: /bin/true, pass_env: [`+older+`] }
change_subscriptions:
  feed: { callback_url: "https://hooks.example/cb", secret_env: `+old+` }
document_sources:
  wiki: { config: { base_url: "https://wiki.example", api_key_env: `+live+` } }
`)
	over := writeYAML(t, dir, "b.yaml", "auth: { gates: { gh: { client_secret_env: "+live+" }, gh2: { client_secret_env: "+live+" } } }\n")
	cfg, err := Load(base, over)
	if err != nil {
		t.Fatal(err)
	}
	for where, holds := range map[string]string{
		"change_subscriptions.feed: secret_env":     "forward-auth-hmac", // the gate `proxy` uses it too
		"document_sources.wiki: config.api_key_env": "own secrets",
		"mcp_servers.local: pass_env":               "own secrets",
	} {
		if !warned(cfg, where, holds) {
			t.Errorf("no warning for %s in %q", where, cfg.Warnings)
		}
	}
}

// The two other readers of a layer's text before expansion.
func TestRawLayerReaders_ReadAFileThatParsesOnlyOnceExpanded(t *testing.T) {
	path := writeYAML(t, t.TempDir(), "op.yaml", "presets: [base]\nstorage: { pg_dsn: ${LOOMCYCLE_SCANTEST_DSN} }\n")
	if names, present, err := ReadPresetsKey(path); err != nil || !present || strings.Join(names, ",") != "base" {
		t.Errorf("ReadPresetsKey = %q, %v, %v", names, present, err)
	}
	if got, err := PgDSNLayer([]Layer{{Name: path}}); err != nil || got != path {
		t.Errorf("PgDSNLayer = %q, %v", got, err)
	}
	ref := writeYAML(t, filepath.Dir(path), "ref.yaml", "presets: [\"${LOOMCYCLE_SCANTEST_DSN}\"]\n")
	_, _, err := ReadPresetsKey(ref)
	wantError(t, err, "an entry uses ${...}")
}

// Wherever a reference may stand in yaml, the stubbed text parses whenever the
// expanded text does, and has the same shape: no stub adds or removes a key, an
// item or a quote.
func TestStubEnvRefs_KeepsTheShapeOfTheExpandedText(t *testing.T) {
	samples := []string{"word", "12", "https://h.example:8443/p?q=1", "a b", ""}
	for name, src := range map[string]string{
		"plain scalar":           "a: ${LOOMCYCLE_SCANTEST_V}\nb: 1\n",
		"inside a plain scalar":  "a: x${LOOMCYCLE_SCANTEST_V}y\n",
		"double quotes":          "a: \"x ${LOOMCYCLE_SCANTEST_V}: #y\"\n",
		"single quotes":          "a: 'it''s ${LOOMCYCLE_SCANTEST_V}'\n",
		"flow map value":         "a: { u: ${LOOMCYCLE_SCANTEST_V}, v: 1 }\n",
		"flow map, no spaces":    "a: {u: ${LOOMCYCLE_SCANTEST_V}}\n",
		"flow sequence":          "a: [x, ${LOOMCYCLE_SCANTEST_V}]\n",
		"block sequence":         "a:\n  - ${LOOMCYCLE_SCANTEST_V}\n  - z\n",
		"part of a key":          "k${LOOMCYCLE_SCANTEST_W}: 1\n",
		"two keys":               "${LOOMCYCLE_SCANTEST_W}: 1\n${LOOMCYCLE_SCANTEST_X}: 2\n",
		"flow map key":           "a: { ${LOOMCYCLE_SCANTEST_W}: 1 }\n",
		"literal block":          "a: |\n  one ${LOOMCYCLE_SCANTEST_V}\n  two: {\nb: 1\n",
		"folded block":           "a: >-\n  ${LOOMCYCLE_SCANTEST_V}\n  two\nb: 1\n",
		"comment":                "a: 1 # ${LOOMCYCLE_SCANTEST_V}\n",
		"anchor and alias":       "a: &n${LOOMCYCLE_SCANTEST_W} { x: 1 }\nb: *n${LOOMCYCLE_SCANTEST_W}\n",
		"merge key":              "a: &n { x: ${LOOMCYCLE_SCANTEST_V} }\nb: { <<: *n, y: 2 }\n",
		"!prepend":               "a: !prepend [${LOOMCYCLE_SCANTEST_V}, x]\n",
		"!append":                "a: !append\n  - ${LOOMCYCLE_SCANTEST_V}\n",
		"two documents":          "a: [${LOOMCYCLE_SCANTEST_V}]\n---\nb: 1\n",
		"a doubled dollar":       "a: $${LOOMCYCLE_SCANTEST_V}\n",
		"a default form":         "a: \"${run.credentials.x:-${LOOMCYCLE_SCANTEST_V}}\"\n",
		"not in the grammar":     "a: ${LOOMCYCLE_SCANTEST_V:-x}\n",
		"nested":                 "a: ${A${LOOMCYCLE_SCANTEST_V}}\n",
		"unterminated":           "a: ${LOOMCYCLE_SCANTEST_V\n",
		"text like a stub":       "envref0e: ${LOOMCYCLE_SCANTEST_V}\n",
		"a name not expanded":    "a: ${SCANTEST_OTHER}\n",
		"twice on one line":      "a: { u: ${LOOMCYCLE_SCANTEST_V}/${LOOMCYCLE_SCANTEST_W} }\n",
		"eleven different names": "a: [${A0},${A1},${A2},${A3},${A4},${A5},${A6},${A7},${A8},${A9},${A10}]\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_SCANTEST_W", "w1")
			t.Setenv("LOOMCYCLE_SCANTEST_X", "x1")
			stubbed, restore := stubEnvRefs(src, nil)
			// One pass, as the expander makes: what it joins up is no reference.
			if name != "nested" && envVarRe.MatchString(stubbed) {
				t.Errorf("a reference is left in %q", stubbed)
			}
			if got := restore.Replace(stubbed); got != src {
				t.Errorf("restored text = %q, want %q", got, src)
			}
			var stub yaml.Node
			stubErr := yaml.Unmarshal([]byte(stubbed), &stub)
			for _, v := range samples {
				t.Setenv("LOOMCYCLE_SCANTEST_V", v)
				expanded := expandEnv(src)
				var want yaml.Node
				if yaml.Unmarshal([]byte(expanded), &want) != nil {
					continue
				}
				if stubErr != nil {
					t.Errorf("%q parses, its stub %q does not: %v", expanded, stubbed, stubErr)
				} else if v != "" && shape(&stub) != shape(&want) {
					t.Errorf("shape of %q = %s, want %s", stubbed, shape(&stub), shape(&want))
				}
			}
		})
	}
}

// shape writes a node's structure without its scalars' values.
func shape(n *yaml.Node) string {
	out := map[yaml.Kind]string{yaml.DocumentNode: "D", yaml.MappingNode: "M", yaml.SequenceNode: "S", yaml.ScalarNode: "v", yaml.AliasNode: "*"}[n.Kind]
	if n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle|yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		out += "q"
	}
	if len(n.Content) > 0 {
		out += "("
		for _, c := range n.Content {
			out += shape(c)
		}
		out += ")"
	}
	return out
}

// A layer that parses only when it is written out again keeps its aliases,
// merge keys and list tags.
func TestExpandLayer_WritesAKeptReferenceWhereYAMLNeedsQuotes(t *testing.T) {
	t.Setenv(ownPrincipal, "secret")
	t.Setenv("LOOMCYCLE_SCANTEST_V", "word")
	forgetOwnSecret(t, ownPrincipal)
	const src = "a: &n { x: ${" + ownPrincipal + "}, p: ${LOOMCYCLE_SCANTEST_V} }\nb: { <<: *n, y: 2 }\nc: !append [z${" + ownPrincipal + "}]\n"
	if got := expandLayer(src); got != expandEnv(src) || !strings.Contains(got, "secret") {
		t.Errorf("with no name declared, expandLayer = %q, want expandEnv's text", got)
	}
	scannedSecretEnvs.add(ownPrincipal)
	var doc struct {
		B map[string]string
		C yaml.Node
	}
	if err := yaml.Unmarshal([]byte(expandLayer(src)), &doc); err != nil {
		t.Fatal(err)
	}
	if ref := "${" + ownPrincipal + "}"; doc.B["x"] != ref || doc.B["p"] != "word" || doc.B["y"] != "2" ||
		doc.C.Tag != tagAppend || len(doc.C.Content) != 1 || doc.C.Content[0].Value != "z"+ref {
		t.Errorf("read back b = %v, c = %s %v", doc.B, doc.C.Tag, doc.C.Content)
	}
	const broken = "a: ]${" + ownPrincipal + "}\n"
	if got := expandLayer(broken); got != broken {
		t.Errorf("a layer that is no yaml came back as %q", got)
	}
}

// A layer that is no yaml does not stop the scan of the next one. A value that
// is not a variable's name is not registered, and neither is a stub.
func TestDenyDeclaredPrincipalBearers_RegistersOnlyNames(t *testing.T) {
	t.Setenv("LOOMCYCLE_SCANTEST_V", "not-a-name")
	forgetOwnSecret(t, ownPrincipal, ownGate, "not-a-name")
	denyDeclaredPrincipalBearers([]Layer{
		{Name: "broken.yaml", Data: []byte(strings.Replace(scanPrincipal, ownPrincipal, ownGate, 1) + "x: ]\n")},
		{Name: "gone-" + t.Name() + ".yaml"},
		{Name: "refs", Data: []byte("principals: { a: { token_env: ${LOOMCYCLE_SCANTEST_V} }, b: { token_env: \"${SCANTEST_OTHER}\" } }\n")},
		{Name: "good", Data: []byte(scanPrincipal + flowRef)},
	})
	if !envNameDenied(ownPrincipal) {
		t.Error("the name in the last layer is not known")
	}
	for _, name := range []string{"not-a-name", "${SCANTEST_OTHER}", "envref0e", "envref1e"} {
		if envNameDenied(name) {
			t.Errorf("%q is registered as a name", name)
		}
	}
}

// Names only, each once, and no more than the bound. A
// comment is no setting.
func TestKeptRefsWarning_NamesEachReferenceOnce(t *testing.T) {
	var all, src []string
	for i := range maxKeptNames + 2 {
		name := "LOOMCYCLE_SCANTEST_KEPT" + string(rune('A'+i))
		t.Setenv(name, "secret-value")
		scannedSecretEnvs.add(name)
		all = append(all, name)
		src = append(src, "k"+name+": [\"${"+name+"}\", \"x ${"+name+"}\"] # ${LOOMCYCLE_AUTH_TOKEN}\n")
	}
	forgetOwnSecret(t, all...)
	got := strings.Join(keptRefsWarnings("op.yaml", expandEnv(strings.Join(src, "")+"o: \"${SCANTEST_OTHER}\"\n")), "\n")
	if !strings.Contains(got, "op.yaml: ${"+all[0]+"}, ") || strings.Count(got, "${") != maxKeptNames || !strings.Contains(got, " and 2 more stay") {
		t.Errorf("warning = %q", got)
	}
	for _, not := range []string{"secret-value", "AUTH_TOKEN", "OTHER"} {
		if strings.Contains(got, not) {
			t.Errorf("the warning holds %q", not)
		}
	}
	if got := keptRefsWarnings("op.yaml", "a: 1 # ${"+all[0]+"}\n"); len(got) > 0 {
		t.Errorf("warning for a comment: %q", got)
	}
}

// The warning tells the operator what to do with the line: take it out where
// loomcycle reads the variable itself, give any other setting its own variable.
// A prompt's text is no setting.
func TestKeptRefsWarning_SaysWhatToDoWithTheLine(t *testing.T) {
	const remove, own = "Remove", "Give the setting a variable of its own"
	for name, tc := range map[string]struct {
		src   string
		wants []string // one per line
	}{
		"the store's address":              {"storage: { pg_dsn: \"${LOOMCYCLE_PG_DSN}\" }\n", []string{"op.yaml: storage.pg_dsn is not needed"}},
		"every address of the storage":     {"storage:\n  pg_dsn: ${LOOMCYCLE_PG_DSN}\n  pg_direct_dsn: ' ${LOOMCYCLE_PG_DIRECT_DSN}'\n  sqlmem_pg_dsn: ${LOOMCYCLE_SQLMEM_PG_DSN}\n", []string{"op.yaml: storage.pg_dsn, storage.pg_direct_dsn, storage.sqlmem_pg_dsn are not needed"}},
		"an address in another's place":    {"storage: { pg_dsn: \"${LOOMCYCLE_PG_DIRECT_DSN}\" }\n", []string{own}},
		"a part of an address":             {"storage: { pg_dsn: \"${LOOMCYCLE_PG_DSN}?x=1\" }\n", []string{own}},
		"the same name in both":            {"storage: { pg_dsn: \"${LOOMCYCLE_PG_DSN}\" }\nmcp_servers: { p: { env: { D: \"${LOOMCYCLE_PG_DSN}\" } } }\n", []string{remove, own}},
		"one name":                         {"a: \"${LOOMCYCLE_AUTH_TOKEN}\"\n", []string{"${LOOMCYCLE_AUTH_TOKEN} stays as written: it names"}},
		"two names":                        {"a: \"${LOOMCYCLE_AUTH_TOKEN}${LOOMCYCLE_SECRET_KEY}\"\n", []string{"stay as written: each names"}},
		"a prompt and a skill":             {"agents: { a: { system_prompt: \"set ${LOOMCYCLE_AUTH_TOKEN}\" } }\nskills:\n  s:\n    body: |\n      set ${LOOMCYCLE_AUTH_TOKEN}\n", nil},
		"a block scalar that is no prompt": {"mcp_servers:\n  p:\n    headers:\n      A: >-\n        Bearer ${LOOMCYCLE_AUTH_TOKEN}\n", []string{own}},
		"a key of that name elsewhere":     {"mcp_servers: { p: { env: { system_prompt: \"${LOOMCYCLE_AUTH_TOKEN}\" } } }\n", []string{own}},
	} {
		t.Run(name, func(t *testing.T) {
			got := keptRefsWarnings("op.yaml", tc.src)
			if len(got) != len(tc.wants) {
				t.Fatalf("warnings = %q, want %d", got, len(tc.wants))
			}
			for i, want := range tc.wants {
				if !strings.Contains(got[i], want) {
					t.Errorf("warning = %q, want it to say %q", got[i], want)
				}
				if strings.Contains(got[i], remove) && strings.Contains(got[i], own) {
					t.Errorf("warning gives both advices: %q", got[i])
				}
			}
		})
	}
}

// loomcycle reads those settings' variables itself, as the warning says.
func TestLoad_TheStorageAddressesComeFromTheEnvironment(t *testing.T) {
	src := yamlDefaults + "storage:\n"
	for setting, env := range settingsReadFromEnv {
		t.Setenv(env, "postgres://u@h/"+env)
		src += "  " + strings.TrimPrefix(setting, "storage.") + ": ${" + env + "}\n"
	}
	s := mustLoadYAML(t, src).Storage
	for env, got := range map[string]string{"LOOMCYCLE_PG_DSN": s.PgDSN, "LOOMCYCLE_PG_DIRECT_DSN": s.PgDirectDSN, "LOOMCYCLE_SQLMEM_PG_DSN": s.SqlMemPgDSN} {
		if got != "postgres://u@h/"+env {
			t.Errorf("%s: the setting holds %q", env, got)
		}
	}
	if len(settingsReadFromEnv) != 3 {
		t.Errorf("settingsReadFromEnv has %d settings, this test checks 3", len(settingsReadFromEnv))
	}
}

// Every setting of the principals and the auth block that names a credential's
// variable, found by walking the config type, is read by the scan. A setting no
// resolver registers fails here too.
func TestOwnSecretNamesIn_ReadsEveryCredentialSettingOfSignIn(t *testing.T) {
	c := &Config{}
	n := 0
	fillStrings(reflect.ValueOf(&c.Principals).Elem(), &n)
	fillStrings(reflect.ValueOf(&c.Auth).Elem(), &n)
	want := c.CredentialEnvNames()
	if len(want) < 7 {
		t.Fatalf("the walk found %d settings, want the 7 known ones at least", len(want))
	}
	text, err := yaml.Marshal(map[string]any{"principals": c.Principals, "auth": c.Auth})
	if err != nil {
		t.Fatal(err)
	}
	got := ownSecretNamesIn(string(text))
	read := map[string]bool{}
	for _, name := range slices.Concat(got.early, got.late, got.forwardAuth) {
		read[name] = true
	}
	for name := range want {
		if !read[name] {
			for _, line := range strings.Split(string(text), "\n") {
				if strings.HasSuffix(line, ": "+name) {
					t.Errorf("the scan does not read %s", strings.TrimSpace(line))
				}
			}
		}
	}
	if len(read) != len(want) {
		t.Errorf("the scan reads %d names, the config type has %d", len(read), len(want))
	}
}

// fillStrings gives every string a text of its own, and every map and slice one
// element.
func fillStrings(v reflect.Value, n *int) {
	switch v.Kind() {
	case reflect.String:
		*n++
		v.SetString(fmt.Sprintf("FILL_%d", *n))
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillStrings(v.Elem(), n)
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fillStrings(v.Field(i), n)
			}
		}
	case reflect.Map:
		key, elem := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fillStrings(key, n)
		fillStrings(elem, n)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, elem)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillStrings(v.Index(0), n)
	}
}
