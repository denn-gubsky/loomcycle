package keyrotation

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// The RFC JE census. A store that seals or signs under a key derived from
// LOOMCYCLE_SECRET_KEY and is not counted by Survey is one an operator loses
// when they remove the previous key on this package's word. So the uses of
// the key are listed here, each with the store it writes to, or with why
// nothing of it is kept. A new one fails until it is placed.
//
// What it catches is by name, in non-test code under cmd and internal: a read
// of an Env.SecretKey field, a call that builds a sealer, seals, derives a
// key, hashes under the token or password pepper or MACs under the password
// pepper, and most of those taken as a value instead of called. It does not
// follow a key once it is in a variable, a parameter or a field of another
// name, it does not see Hash or MAC taken as a value (fields of other types
// have those names), and it counts the uses in a function without judging them. A new way to use the key under a
// new name needs a case in keyCall.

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

	"internal/store/storetest/credential_putif.go:testOAuthConnectWritesOverItsOwnWrite NewSealer":             {noStore + "a contract test's own key, not the deployment's", 1},
	"internal/store/storetest/credential_times.go:testCredentialDefEngineWritesAnswerTheStoredTimes NewSealer": {noStore + "a contract test's own key, not the deployment's", 1},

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

	// Reads of the key itself, each handed to one of the calls listed here.
	"cmd/loomcycle/audit_cmd.go:runAuditVerify .SecretKey":                     {StoreAuditChain, 2},
	"cmd/loomcycle/boot_audit.go:auditRetentionKeys .SecretKey":                {StoreAuditChain, 2},
	"cmd/loomcycle/boot_audit.go:openAuditSink .SecretKey":                     {StoreAuditChain, 2},
	"cmd/loomcycle/boot_config.go:initTelemetry .SecretKey":                    {noStore + "user_hash on exported spans", 1},
	"cmd/loomcycle/boot_wire.go:wireCredentials .SecretKey":                    {noStore + "the sealer, and the boot line's key ids", 4},
	"cmd/loomcycle/secrets_cmd.go:secretsKeys .SecretKey":                      {noStore + "this package's own reading", 3},
	"internal/api/http/authgate_manage.go:PasswordGatesFromConfig .SecretKey":  {StorePasswords, 4},
	"internal/api/http/client_tools_ticket.go:clientToolsTicketKey .SecretKey": {shortLived + "a 30 second ticket", 1},
	"internal/api/http/secrets_status.go:secretsStatus .SecretKey":             {noStore + "this package's own reading", 2},
	"internal/config/audit.go:checkAuditKey .SecretKey":                        {noStore + "whether one is set", 1},
	"internal/config/auth.go:resolvePasswordGate .SecretKey":                   {noStore + "whether one is set", 1},
	"internal/config/auth_device.go:resolveDeviceGate .SecretKey":              {noStore + "whether one is set", 1},
	"internal/config/token_pepper.go:TokenHasher .SecretKey":                   {StoreOperatorTokens, 2},

	// Hashes under the token pepper.
	"internal/tools/builtin/operatortokendef.go:execCreate Hash":                {StoreOperatorTokens, 1},
	"internal/tools/builtin/operatortokendef.go:rotateRow Hash":                 {StoreOperatorTokens, 1},
	"internal/tools/builtin/operatortokendef_scrape.go:createTenantScrape Hash": {StoreOperatorTokens, 1},
	"internal/api/http/users_tokens.go:handleMintUserToken Hash":                {StoreOperatorTokens, 1},
	"internal/api/http/authgate_token.go:issueGateTokenFor Hash":                {StoreOperatorTokens, 1},
	"internal/api/http/token_rewrap.go:RewrapTokenRows Wrap":                    {StoreOperatorTokens, 1},
	"internal/auth/token_hasher.go:WrappedHash Wrap":                            {noStore + "a form to look a token up by", 1},
	"internal/api/http/auth_principal.go:resolvePrincipal Hash":                 {noStore + "looks a token up", 1},
	"internal/api/http/token_rewrap.go:tokenRowByBearer Hash":                   {noStore + "looks a token up", 1},
	"internal/api/http/ui_session.go:credentialMAC Hash":                        {shortLived + "binds a web session to its credential; a session it no longer fits ends", 1},
	"internal/api/http/ui_session.go:credentialBinding Hash":                    {shortLived + "binds a web session to its credential", 2},
	"internal/api/http/ui_session.go:boundCredentialPrincipal Hash":             {shortLived + "binds a web session to its credential", 2},
	"internal/api/http/client_tools_ticket.go:ticketBinding Hash":               {shortLived + "a 30 second ticket", 2},
	"internal/api/http/client_tools_ticket.go:ticketCredMAC Hash":               {shortLived + "a 30 second ticket", 1},
	"internal/api/http/client_tools_ticket.go:ticketCredentialPrincipal Hash":   {shortLived + "a 30 second ticket", 2},
	"internal/api/http/authgate_device.go:userCodeHash Hash":                    {shortLived + "a device sign-in in progress", 1},
	"internal/api/http/authgate_device.go:deviceCredMAC Hash":                   {shortLived + "a device sign-in in progress", 1},
	"internal/api/http/authgate_device.go:deviceKey Hash":                       {shortLived + "a sign-in throttle counter's name", 1},
	"internal/api/http/authgate_external.go:gateSourceKey Hash":                 {shortLived + "a sign-in throttle counter's name", 1},
	"internal/api/http/authgate_passkey.go:passkeyFailKey Hash":                 {shortLived + "a sign-in throttle counter's name", 1},
	"internal/api/http/bearer_throttle.go:bearerSourceKey Hash":                 {shortLived + "a sign-in throttle counter's name", 1},
	"internal/api/http/gate_invitations.go:invitationAllowed Hash":              {shortLived + "a throttle counter's name", 1},
	"internal/api/http/oauth_oidc.go:oidcUserinfoFailKey Hash":                  {shortLived + "a throttle counter's name", 1},
	"internal/api/http/oauth_server.go:oauthAllowed Hash":                       {shortLived + "a throttle counter's name", 1},
	"internal/api/http/oauth_server.go:oauthConfidentialAllowed Hash":           {shortLived + "a throttle counter's name", 2},
	"internal/api/http/sign_in_starts.go:startAllowed Hash":                     {shortLived + "the name of a counter of started sign-ins (web, app, device), over within half an hour; a new key starts new counts", 1},
	"internal/api/http/auth_watch.go:watchedSourceKey Hash":                     {shortLived + "the sign-in guard's name for an address; a new key starts new names", 1},
	"internal/api/http/auth_watch.go:guessFingerprint Hash":                     {shortLived + "the sign-in guard's fingerprint of a wrong guess", 1},
	"internal/api/http/workspace_exposure_frame.go:exposureFrameWho Hash":       {shortLived + "who opened a frame, for its session", 1},

	// Hashes under the password pepper.
	"internal/api/http/authgate_password.go:checkPassword Hash":        {StorePasswords, 1},
	"internal/api/http/authgate_password.go:handleChangePassword Hash": {StorePasswords, 1},
	"internal/api/http/authgate_password.go:handleCompleteReset Hash":  {StorePasswords, 1},
	"internal/api/http/authgate_password.go:handleRedeemInvite Hash":   {StorePasswords, 1},
	"internal/api/http/authgate_password.go:handleTOTPRemove Hash":     {StorePasswords, 1},
	"internal/tools/builtin/crypto.go:execHash Hash":                   {noStore + "a plain digest, not a key's", 1},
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
				for _, use := range keyUsesIn(decl) {
					found[rel+":"+use]++
				}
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

// keyUsesIn lists the key uses in one top-level declaration, as "name use":
// the function's name, or the first name a var or const block declares, so a
// function literal kept in a package variable is seen too.
func keyUsesIn(decl ast.Decl) []string {
	name := ""
	switch d := decl.(type) {
	case *ast.FuncDecl:
		name = d.Name.Name
	case *ast.GenDecl:
		for _, spec := range d.Specs {
			if v, ok := spec.(*ast.ValueSpec); ok && name == "" {
				name = v.Names[0].Name
			}
		}
	}
	var uses []string
	called := map[ast.Expr]bool{}
	ast.Inspect(decl, func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.CallExpr:
			called[e.Fun] = true
			if use := keyCall(e); use != "" {
				uses = append(uses, name+" "+use)
			}
		case *ast.SelectorExpr:
			switch sel := e.Sel.Name; {
			case sel == "SecretKey" || sel == "SecretKeyPrevious":
				uses = append(uses, name+" .SecretKey")
			case !called[e] && (sel == "Seal" || sel == "SealTOTP" || sel == "NewSealer" || keyDerivations[sel]):
				uses = append(uses, name+" "+sel+" as a value")
			}
		}
		return true
	})
	return uses
}

// keyDerivations are credential's functions that derive a key from the
// master key.
var keyDerivations = map[string]bool{"DeriveTokenPepper": true, "DerivePasswordPepper": true, "DeriveAuditChainKey": true,
	"DeriveOTelUserKey": true, "DeriveClientToolsTicketKey": true}

// keyCall names the key use a call is, or "". The credential sealer's Seal is
// told from an AEAD's (four arguments), the audit chain's (none) and
// cryptoops.Seal (a package function) by its two arguments; the hashers' Hash
// from a git reference's by having any.
func keyCall(call *ast.CallExpr) string {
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
	case name == "Hash" && len(call.Args) > 0:
		return name
	case name == "Wrap" && len(call.Args) == 1:
		return name
	case name == "SealTOTP", name == "NewSealer", name == "RecoveryHash", name == "RecoveryHashes":
		return name
	case strings.HasPrefix(name, "Derive") && len(call.Args) == 1:
		return name
	}
	return ""
}

func TestKeyUsesIn_SeesEachWayOfUsingTheKey(t *testing.T) {
	const src = `package p
var keep = func(s S, v []byte, id I) { s.Seal(v, id) }
func (x T) hash() { x.h.Hash("a"); ref.Hash(); aead.Seal(a, b, c, d) }
func value() { f := s.Seal; g := credential.DeriveTokenPepper; use(f, g) }
func raw() { hkdf(cfg.Env.SecretKey, cfg.Env.SecretKeyPrevious) }
`
	file, err := parser.ParseFile(token.NewFileSet(), "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range file.Decls {
		got = append(got, keyUsesIn(d)...)
	}
	want := []string{"keep Seal", "hash Hash", "value Seal as a value", "value DeriveTokenPepper as a value", "raw .SecretKey", "raw .SecretKey"}
	if !slices.Equal(got, want) {
		t.Errorf("uses = %q\nwant   %q", got, want)
	}
}
