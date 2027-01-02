package authguard_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// credentialChecks are the functions that say whether a presented credential is
// good, and the names the resolver is passed around under. A surface that
// compares a secret of its own (the conversion service's admit) is not found by
// these: add it to guarded by hand.
var credentialChecks = map[string]bool{
	"resolvePrincipal": true, "ResolvePrincipal": true,
	"principalResolver": true, "PrincipalResolver": true,
	"CompareBearer": true, "MatchDeclared": true,
	"OperatorTokenDefGetByTokenHash": true, "tokenRowByBearer": true,
	"authenticateRequest": true, "NewBaseAuthGate": true,
}

// guarded are the functions that take a credential from a caller and ask the
// guard about it. Each must call Before and After.
var guarded = map[string]bool{
	"internal/api/http/auth_principal.go:authMiddleware":   true,
	"internal/api/http/ui_session.go:handleUILogin":        true,
	"internal/api/grpc/server.go:authenticate":             true,
	"internal/api/a2a/auth.go:FrontierAuthenticator":       true,
	"internal/workspace/dispatch/dispatch.go:authenticate": true,
	"internal/conversion/dispatch/dispatch.go:admit":       true,
}

// unguarded are the functions that use a credential check and do not ask the
// guard, each with why that is right.
var unguarded = map[string]string{
	"internal/api/http/auth_principal.go:ResolvePrincipal":               "the resolver itself",
	"internal/api/http/auth_principal.go:resolvePrincipalUncached":       "the resolver itself",
	"internal/api/http/token_rewrap.go:lookupOlderTokenForm":             "the resolver itself",
	"internal/api/http/token_rewrap.go:tokenRowByBearer":                 "the resolver itself",
	"internal/api/http/document_feed.go:reauthenticateFeed":              "asks again about the credential authMiddleware admitted",
	"internal/api/http/document_feed.go:credentialExpiry":                "reads the expiry of the credential authMiddleware admitted",
	"internal/api/grpc/server.go:streamReauth":                           "asks again about the bearer of the stream's opening metadata, which authenticate admitted; a client cannot change it while the stream is open",
	"internal/api/http/oauth_server.go:handleOAuthRevoke":                "finds only minted tokens; the client secret is counted per client and address (oauthConfidentialAllowed), and signIn holds the refusal",
	"internal/auth/declared.go:MatchDeclared":                            "the resolver itself",
	"internal/api/http/auth_principal.go:authenticateRequest":            "called by authMiddleware, which asks",
	"internal/api/http/ui_session.go:gateFor":                            "the token gate, which handleUILogin asks for",
	"internal/workspace/dispatch/dispatch.go:authorize":                  "called by authenticate, which asks; and by the recheck of an attached worker, which presents nothing new",
	"internal/api/grpc/server.go:New":                                    "wiring",
	"cmd/loomcycle/boot_inbound.go:mountA2AServer":                       "wiring",
	"cmd/loomcycle/boot_listen.go:startListeners":                        "wiring",
	"cmd/loomcycle/boot_server.go:wireServerCatalog":                     "wiring",
	"internal/api/http/client_tools_ticket.go:ticketCredentialPrincipal": "resolves the server's own configured secret behind a one-time ticket",
	"internal/api/http/ui_session.go:boundCredentialPrincipal":           "resolves the server's own configured secret behind a session",
	"internal/api/http/workspace_surface_start.go:starterTokenPrincipal": "resolves the server's own configured secret of a recorded starter",
	"internal/api/webhook/signature.go:verifySignatureCounted":           "a webhook signature: no person signs in; its one caller, Receiver.verify, asks Deliveries",
}

// wirings is how often each wiring function names the resolver.
var wirings = map[string]int{
	"internal/api/grpc/server.go:New":                2, // the field and the config's
	"cmd/loomcycle/boot_inbound.go:mountA2AServer":   1,
	"cmd/loomcycle/boot_listen.go:startListeners":    2, // the field and the value
	"cmd/loomcycle/boot_server.go:wireServerCatalog": 1,
}

// Every caller of the token resolver goes through the guard or says why not.
// A2A once called the resolver directly and so had no limit at all.
func TestCensus_EveryCredentialCheckIsGuarded(t *testing.T) {
	root := filepath.Join("..", "..")
	found := map[string]int{}
	asks := map[string]map[string]bool{}
	fset := token.NewFileSet()
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "node_modules" || d.Name() == "testdata") {
				return filepath.SkipDir
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			// The store implements the lookup; it decides nothing.
			if strings.HasPrefix(filepath.ToSlash(rel), "internal/store/") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, decl := range f.Decls {
				var body ast.Node = decl
				name := "package level"
				if fn, ok := decl.(*ast.FuncDecl); ok {
					if fn.Body == nil {
						continue
					}
					body, name = fn.Body, fn.Name.Name
				} else if gen, ok := decl.(*ast.GenDecl); !ok || gen.Tok != token.VAR {
					continue
				}
				key := filepath.ToSlash(rel) + ":" + name
				ast.Inspect(body, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok && credentialChecks[id.Name] {
						found[key]++
					}
					// time.Time has a Before and an After too, of one argument.
					if call, ok := n.(*ast.CallExpr); ok && len(call.Args) >= 2 {
						if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Before" || sel.Sel.Name == "After") {
							if asks[key] == nil {
								asks[key] = map[string]bool{}
							}
							asks[key][sel.Sel.Name] = true
						}
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var unknown []string
	for key := range found {
		if !guarded[key] && unguarded[key] == "" {
			unknown = append(unknown, key)
		}
	}
	sort.Strings(unknown)
	for _, key := range unknown {
		t.Errorf("%s checks a credential and is in neither list: ask the guard Before and After, or say in unguarded why it need not", key)
	}
	for key := range guarded {
		if !asks[key]["Before"] || !asks[key]["After"] {
			t.Errorf("%s does not call the guard's Before and After", key)
		}
	}
	// A new surface gets the resolver where the server is wired together.
	for key, want := range wirings {
		if found[key] != want {
			t.Errorf("%s hands out the resolver %d time(s), want %d: a new surface must ask the guard (and be in guarded); then change the number", key, found[key], want)
		}
	}
	for key := range unguarded {
		if found[key] == 0 {
			t.Errorf("%s no longer checks a credential: remove it from unguarded", key)
		}
	}
}
