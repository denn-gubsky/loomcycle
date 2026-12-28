package keyrotation

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The RFC JE census. A store that seals or signs under a key derived from
// LOOMCYCLE_SECRET_KEY and is not counted by Survey is one an operator loses
// when they remove the previous key on this package's word. So every call
// that seals a value, builds a sealer, derives a key or MACs under the
// password pepper is listed here with the store it writes to, or with why
// nothing of it is kept. A new call fails until it is placed.

const (
	shortLived = "short-lived: "
	noStore    = "stores nothing: "
)

// keyUses maps `file:function callee` to a Survey store or a reason starting
// with shortLived or noStore, and the number of such calls.
var keyUses = map[string]struct {
	where string
	calls int
}{
	// Sealed values.
	"internal/credential/backend.go:sealInline Seal":                   {StoreCredentials, 1},
	"internal/credential/cryptokey.go:sealVersion Seal":                {StoreCredentials, 1},
	"internal/credential/cryptokey.go:PutExternalCryptoKey Seal":       {StoreCredentials, 1},
	"internal/credential/oauth.go:sealStaticClient Seal":               {StoreCredentials, 1},
	"internal/credential/oauth.go:casOAuth Seal":                       {StoreCredentials, 1},
	"internal/credential/oauthcode.go:newCodeState Seal":               {shortLived + "the state of an OAuth connect in progress", 1},
	"internal/authgate/password/totp.go:SealTOTP Seal":                 {StoreTOTPSecrets, 1},
	"internal/api/http/authgate_password.go:secondFactorRows SealTOTP": {StoreTOTPSecrets, 1},
	"internal/api/http/authgate_password.go:newEnrolment Seal":         {shortLived + "a pending authenticator enrolment, held by the page", 1},
	"internal/api/http/oauth_oidc.go:oidcNewKey Seal":                  {StoreOIDCSigningKeys, 1},
	"internal/api/http/queued_runs.go:recordQueuedInput Seal":          {StoreQueuedSecrets, 1},
	"internal/cryptoops/hpke.go:sealHPKE Seal":                         {noStore + "an HPKE sender, not the credential sealer", 1},

	"internal/credential/reseal.go:reseal Seal": {noStore + "moves a value already in one of the stores above", 1},

	// The sealers those are made with.
	"internal/keyrotation/status.go:NewKeys NewSealer":                       {noStore + "Reseal, over the stores above", 1},
	"cmd/loomcycle/boot_wire.go:wireCredentials NewSealer":                   {noStore + "opens and seals the stores above", 1},
	"internal/api/http/authgate_manage.go:PasswordGatesFromConfig NewSealer": {noStore + "opens and seals the TOTP secrets above", 1},

	// Keyed hashes.
	"internal/config/token_pepper.go:TokenHasher DeriveTokenPepper":                     {StoreOperatorTokens, 2},
	"internal/api/http/authgate_manage.go:PasswordGatesFromConfig DerivePasswordPepper": {StorePasswords, 2},
	"internal/api/http/authgate_password.go:secondFactorRows RecoveryHash":              {StoreRecoveryCodes, 1},
	"internal/api/http/authgate_password.go:checkSecondFactor RecoveryHashes":           {StoreRecoveryCodes, 1},
	"internal/api/http/authgate_password.go:sourceKey MAC":                              {shortLived + "a sign-in throttle counter's name", 1},
	"internal/api/http/authgate_password.go:sourceLoginKey MAC":                         {shortLived + "a sign-in throttle counter's name", 1},
	"internal/api/http/authgate_password.go:loginTurnKey MAC":                           {shortLived + "one sign-in check at a time per login", 1},
	"internal/tools/builtin/crypto_kms.go:execExternal MAC":                             {noStore + "a MAC an external KMS makes", 2},

	// The audit chain.
	"cmd/loomcycle/boot_audit.go:openAuditSink DeriveAuditChainKey":       {StoreAuditChain, 2},
	"cmd/loomcycle/boot_audit.go:auditRetentionKeys DeriveAuditChainKey":  {StoreAuditChain, 2},
	"cmd/loomcycle/audit_cmd.go:runAuditVerify DeriveAuditChainKey":       {StoreAuditChain, 2},
	"cmd/loomcycle/audit_cmd.go:runAuditVerifyExport DeriveAuditChainKey": {StoreAuditChain, 2},

	// The rest.
	"cmd/loomcycle/boot_config.go:initTelemetry DeriveOTelUserKey":                             {noStore + "user_hash on exported spans; old spans stop matching", 1},
	"cmd/loomcycle/otel_cmd.go:runOtel DeriveOTelUserKey":                                      {noStore + "prints user_hash", 1},
	"internal/api/http/client_tools_ticket.go:clientToolsTicketKey DeriveClientToolsTicketKey": {shortLived + "a 30 second ticket", 1},
	"internal/keyrotation/status.go:deriveIDs DerivePasswordPepper":                            {noStore + "this package's own reading", 1},
	"internal/keyrotation/status.go:deriveIDs DeriveAuditChainKey":                             {noStore + "this package's own reading", 1},
}

// TestKeyUseCensus_EveryUseIsCountedOrShortLived reads the module's source.
func TestKeyUseCensus_EveryUseIsCountedOrShortLived(t *testing.T) {
	root := filepath.Join("..", "..")
	found := map[string]int{}
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				if d.IsDir() && (d.Name() == "node_modules" || d.Name() == "testdata") {
					return filepath.SkipDir
				}
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			// This package's own fixture writes old rows on purpose.
			if strings.HasPrefix(rel, "internal/keyrotation/keyrotationtest/") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
			if err != nil {
				return err
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if call, ok := n.(*ast.CallExpr); ok {
						if callee := keyUse(call); callee != "" {
							found[rel+":"+fn.Name.Name+" "+callee]++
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
	// A floor, so a scan that stops matching cannot pass over nothing.
	if len(found) < len(keyUses)/2 {
		t.Fatalf("found %d uses of the key; the scan no longer sees them", len(found))
	}
	names := make([]string, 0, len(found))
	for k := range found {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		switch use, listed := keyUses[k]; {
		case !listed:
			t.Errorf("%q uses LOOMCYCLE_SECRET_KEY and is not in keyUses: count its store in Survey, or say why it keeps nothing", k)
		case use.calls != found[k]:
			t.Errorf("%q: %d calls, keyUses says %d", k, found[k], use.calls)
		}
	}
	stores := map[string]bool{StoreCredentials: true, StoreTOTPSecrets: true, StoreOIDCSigningKeys: true, StoreQueuedSecrets: true,
		StoreOperatorTokens: true, StorePasswords: true, StoreRecoveryCodes: true, StoreAuditChain: true}
	for k, use := range keyUses {
		if found[k] == 0 {
			t.Errorf("keyUses lists %q, which is gone: remove it", k)
		}
		if !stores[use.where] && !strings.HasPrefix(use.where, shortLived) && !strings.HasPrefix(use.where, noStore) {
			t.Errorf("%q is placed in %q, which is no store of Survey and no reason", k, use.where)
		}
	}
}

// keyUse names the key use a call is, or "". The credential sealer's Seal is
// told from an AEAD's (four arguments), the audit chain's (none) and
// cryptoops.Seal (a package function) by its two arguments.
func keyUse(call *ast.CallExpr) string {
	name := ""
	switch f := call.Fun.(type) {
	case *ast.SelectorExpr:
		name = f.Sel.Name
	case *ast.Ident:
		name = f.Name
	}
	switch {
	case name == "Seal" && len(call.Args) == 2:
		return name
	case name == "MAC" && len(call.Args) == 2:
		return name
	case name == "SealTOTP", name == "NewSealer", name == "RecoveryHash", name == "RecoveryHashes":
		return name
	case strings.HasPrefix(name, "Derive") && len(call.Args) == 1:
		return name
	}
	return ""
}
