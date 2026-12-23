package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strconv"
)

// modelConfigExempt lists, by file, how many reads of the operator's own model
// settings it may make, and why. Every other read goes through the calling
// tenant's configuration (RFC IU; Server.tenantModels in internal/api/http): a
// read of the YAML alone sends a tenant to a model it did not choose. It may
// only shrink.
var modelConfigExempt = map[string]struct {
	n   int
	why string
}{
	"cmd/loomcycle/boot_media.go":            {1, "boot: a media profile's model; the layers carry chat models only until RFC IU P5"},
	"cmd/loomcycle/boot_tools.go":            {4, "boot: logs what the YAML declares"},
	"cmd/loomcycle/main.go":                  {4, "boot: the lane caps, and the resolver's own library, which a request without layers uses"},
	"internal/api/http/audio_speech.go":      {2, "speech voices are the operator's until RFC IU P5"},
	"internal/api/http/tenant_models.go":     {1, "the accessor itself: the operator's prices where the stored ones cannot be read"},
	"internal/api/http/throughput.go":        {1, "names a model for a deployment-wide statistic; no call is routed by it"},
	"internal/throughput/estimator.go":       {1, "the same statistic, before a server gives it its own lookup"},
	"internal/api/http/transcription_stt.go": {1, "speech-to-text is the operator's until RFC IU P5"},
}

var (
	modelConfigFields = map[string]bool{"Models": true, "Tiers": true, "UserTiers": true, "ProviderPriority": true, "Defaults": true, "Pricing": true}
	// modelConfigMethods of config.Config read those fields.
	modelConfigMethods = map[string]bool{"CheckModelKind": true, "ResolveAgentDefModel": true, "ConcreteModel": true}
	// operatorConfigNames are the names an operator's config goes by. A
	// variable assigned from a cfg() call is one too, whatever its name.
	operatorConfigNames = map[string]bool{"cfg": true, "Cfg": true, "conf": true, "yamlCfg": true}
)

// modelConfigReads counts the reads in src of the operator's model settings.
// It goes by names, without type information, so a config held under a new name
// escapes it; that is the price of a rule that runs in seconds.
func modelConfigReads(file string, src []byte) (lines []int, err error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, src, 0)
	if err != nil {
		return nil, err
	}
	for _, d := range f.Decls {
		held := map[string]bool{}
		tenants := map[string]bool{} // cfg := models.Config names a tenant's
		isOperators := func(x ast.Expr) bool {
			switch x := ast.Unparen(x).(type) {
			case *ast.Ident:
				return held[x.Name] || operatorConfigNames[x.Name] && !tenants[x.Name]
			case *ast.SelectorExpr:
				return operatorConfigNames[x.Sel.Name]
			case *ast.CallExpr:
				return callsCfg(x)
			}
			return false
		}
		ast.Inspect(d, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				if len(n.Lhs) != len(n.Rhs) {
					return true
				}
				for i, l := range n.Lhs {
					id, ok := l.(*ast.Ident)
					if !ok {
						continue
					}
					delete(held, id.Name)
					delete(tenants, id.Name)
					if isOperators(n.Rhs[i]) {
						held[id.Name] = true
					} else if sel, ok := n.Rhs[i].(*ast.SelectorExpr); ok && sel.Sel.Name == "Config" {
						tenants[id.Name] = true
					}
				}
			case *ast.SelectorExpr:
				if (modelConfigFields[n.Sel.Name] || modelConfigMethods[n.Sel.Name]) && isOperators(n.X) {
					lines = append(lines, fset.Position(n.Pos()).Line)
				}
			}
			return true
		})
	}
	return lines, nil
}

// providerLookupExempt lists, by file, how many times internal/api/http may ask
// the operator's provider registry (s.providers.Get), and why. Every other
// lookup is Server.providerFor: the registry does not know a tenant's own
// providers, and one the operator added later under the same name would take the
// tenant's calls. It may only shrink.
var providerLookupExempt = map[string]struct {
	n   int
	why string
}{
	"internal/api/http/own_providers.go":     {2, "providerFor itself, and which providers the statistics are kept for"},
	"internal/api/http/key_owner.go":         {1, "the key name of an operator's provider; a tenant's own is asked about first"},
	"internal/api/http/providers_admin.go":   {1, "an admin's probe of the deployment's providers"},
	"internal/api/http/server.go":            {1, "which of the operator's providers have a key"},
	"internal/api/http/throughput.go":        {1, "deployment-wide statistics, which leave tenants' providers out"},
	"internal/api/http/audio_speech.go":      {1, "speech is the operator's until RFC IU P5"},
	"internal/api/http/transcription_stt.go": {1, "speech-to-text is the operator's until RFC IU P5"},
}

// providerLookups counts the calls of <x>.providers.Get in src.
func providerLookups(file string, src []byte) (n int, err error) {
	f, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
	if err != nil {
		return 0, err
	}
	ast.Inspect(f, func(node ast.Node) bool {
		if get, ok := node.(*ast.SelectorExpr); ok && get.Sel.Name == "Get" {
			if reg, ok := get.X.(*ast.SelectorExpr); ok && reg.Sel.Name == "providers" {
				n++
			}
		}
		return true
	})
	return n, nil
}

func callsCfg(c *ast.CallExpr) bool {
	switch fun := c.Fun.(type) {
	case *ast.Ident:
		return fun.Name == "cfg"
	case *ast.SelectorExpr:
		return fun.Sel.Name == "cfg"
	}
	return false
}

// checkModelConfigReads compares the reads found, by file, with the exemptions.
func checkModelConfigReads(found map[string][]int) []string {
	var out []string
	for file, lines := range found {
		ex := modelConfigExempt[file]
		if len(lines) > ex.n {
			at := ""
			for _, l := range lines {
				at += " " + strconv.Itoa(l)
			}
			out = append(out, file+": "+strconv.Itoa(len(lines))+" reads of the operator's model settings, "+strconv.Itoa(ex.n)+" allowed (lines"+at+"): resolve through the tenant's configuration (Server.tenantModels), or exempt the file with its reason")
		}
	}
	for file, ex := range modelConfigExempt {
		if n := len(found[file]); n < ex.n {
			out = append(out, file+": exempt for "+strconv.Itoa(ex.n)+" reads and makes "+strconv.Itoa(n)+": lower its entry")
		}
	}
	sort.Strings(out)
	return out
}
