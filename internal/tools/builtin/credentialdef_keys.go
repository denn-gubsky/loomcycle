package builtin

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/cryptoops"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// CredentialPassphraseField is export_key / import_key's passphrase. Masked out
// of the persisted tool call like create's value: the event is stored before
// the tool runs.
const CredentialPassphraseField = "passphrase"

// Crypto keys (RFC EP) are credentials with usage "crypto": a key type fixed
// at creation, numbered versions, and a min_version below which versions are
// retired. Their material is never shown; the Crypto tool uses them.
//
// Who may do what:
//   - Inside a run, an agent creates, generates and changes crypto keys only in
//     its own agent scope. A key in tenant or user scope is an operator's or a
//     user's, made outside a run.
//   - export_key and import_key move a key between deployments. Only an
//     operator, outside any run: an exported key is the key itself, under a
//     passphrase.

// callInRun reports whether this call is a model's tool call inside a run.
func callInRun(ctx context.Context) bool { return tools.RunID(ctx) != "" }

// isOperatorAdmin reports whether the caller is an administrator: no
// principal (open mode, the stdio MCP), the legacy operator token, or a token
// with substrate:admin.
func isOperatorAdmin(ctx context.Context) bool {
	p, ok := auth.PrincipalFromContext(ctx)
	return !ok || p.Legacy || auth.HasScope(p.Scopes, auth.ScopeAdmin)
}

// keyScopeAllowed refuses a crypto-key change in tenant or user scope from
// inside a run.
func keyScopeAllowed(ctx context.Context, op, scope string) (tools.Result, bool) {
	if callInRun(ctx) && scope != "agent" {
		return errPermission(fmt.Sprintf("%s: inside a run, crypto keys are created and changed only in agent scope", op),
			"Pass scope: \"agent\". Tenant and user keys are made by an operator or the user, outside a run."), false
	}
	return tools.Result{}, true
}

func (c *CredentialDef) execCreateKey(ctx context.Context, tenantID, scope, scopeID string, in credentialDefInput) (tools.Result, error) {
	if kmsKind(in.Backend) {
		return c.execCreateExternal(ctx, credential.Identity{TenantID: tenantID, Scope: scope, ScopeID: scopeID, Name: in.Name}, in)
	}
	if in.Backend != "" && in.Backend != credential.BackendInline {
		return errValidation(fmt.Sprintf("create: backend %q is not one a crypto key can use", in.Backend), "Use inline (the default), vault, aws_kms or gcp_kms."), nil
	}
	if len(in.External) > 0 {
		return errValidation("create: external applies only to backend vault, aws_kms or gcp_kms", "Name the backend."), nil
	}
	if res, ok := keyScopeAllowed(ctx, "create", scope); !ok {
		return res, nil
	}
	if !credNameRe.MatchString(in.Name) {
		return errResult("create: name must match ^[A-Za-z0-9_-]{1,128}$"), nil
	}
	if in.AllowedURLs != nil || in.Username != nil {
		return errValidation("create: allowed_urls and username do not apply to a crypto key", "A crypto key is never sent anywhere; drop them."), nil
	}
	kt, err := cryptoops.ParseHeldKeyType(in.KeyType)
	if err != nil {
		return errValidation("create: "+err.Error(), "A crypto key needs key_type."), nil
	}
	if res, refused := c.PostQuantum.refusesNew("create", kt); refused {
		return res, nil
	}
	if in.Value == "" {
		return errValidation("create: value is required (the key material to import)", "Use op generate to make a new key nobody sees."), nil
	}
	material, err := cryptoops.ParseMaterial(kt, in.Value, in.KeyEncoding)
	if err != nil {
		return errValidation(fmt.Sprintf("create: value is not a valid %s key", kt), materialHint(kt)), nil
	}
	expires, res, ok := parseExpiry("create", in.ExpiresAt)
	if !ok {
		return res, nil
	}
	return c.putKey(ctx, "crypto_key_create", credential.Identity{TenantID: tenantID, Scope: scope, ScopeID: scopeID, Name: in.Name}, kt, material, expires)
}

func (c *CredentialDef) execKeyOp(ctx context.Context, tenantID, scope, scopeID string, in credentialDefInput) (tools.Result, error) {
	if in.Op != "export_key" && in.Op != "import_key" {
		if res, ok := keyScopeAllowed(ctx, in.Op, scope); !ok {
			return res, nil
		}
	}
	if !credNameRe.MatchString(in.Name) {
		return errResult(in.Op + ": name must match ^[A-Za-z0-9_-]{1,128}$"), nil
	}
	if !c.Engine.InlineEnabled() {
		return errResult(in.Op + ": crypto keys need the inline credential store — the operator must set LOOMCYCLE_SECRET_KEY"), nil
	}
	id := credential.Identity{TenantID: tenantID, Scope: scope, ScopeID: scopeID, Name: in.Name}
	if kmsKind(in.Backend) || len(in.External) > 0 {
		return errValidation(in.Op+": backend and external apply only to create", "To use a key an external KMS holds, create it with backend and external."), nil
	}
	switch in.Op {
	case "generate":
		kt, err := cryptoops.ParseHeldKeyType(in.KeyType)
		if err != nil {
			return errValidation("generate: "+err.Error(), "Name the key_type."), nil
		}
		if res, refused := c.PostQuantum.refusesNew("generate", kt); refused {
			return res, nil
		}
		expires, res, ok := parseExpiry("generate", in.ExpiresAt)
		if !ok {
			return res, nil
		}
		material, err := cryptoops.Generate(kt)
		if err != nil {
			return errTransient("generate: could not make a key", "Try again."), nil
		}
		return c.putKey(ctx, "crypto_key_generate", id, kt, material, expires)

	case "rotate":
		meta, err := c.Engine.Get(ctx, id)
		if err != nil {
			return keyOpFailure("rotate", in.Name, scope, err), nil
		}
		if meta.Usage != credential.UsageCrypto {
			return errValidation(fmt.Sprintf("rotate: %q is not a crypto key", in.Name), "Rotate an ordinary credential by creating it again."), nil
		}
		if meta.KeyBackend != "" {
			return keyOpFailure("rotate", in.Name, scope, credential.ErrExternalKey), nil
		}
		kt, err := cryptoops.ParseKeyType(meta.KeyType)
		if err != nil {
			return errBusiness("rotate: the key has a type this build does not know", ""), nil
		}
		if res, refused := c.PostQuantum.refusesNew("rotate", kt); refused {
			return res, nil
		}
		var material []byte
		if in.Value != "" {
			material, err = cryptoops.ParseMaterial(kt, in.Value, in.KeyEncoding)
			if err != nil {
				return errValidation(fmt.Sprintf("rotate: value is not a valid %s key", kt), "Name its key_encoding, or omit value to generate the new version."), nil
			}
		} else if material, err = cryptoops.Generate(kt); err != nil {
			return errTransient("rotate: could not make a key", "Try again."), nil
		}
		m, err := c.changeKey(ctx, "crypto_key_rotate", id, meta.KeyType, 0, func(ctx context.Context) (credential.Meta, error) {
			return c.Engine.RotateCryptoKey(ctx, id, material)
		})
		if err != nil {
			return keyOpFailure("rotate", in.Name, scope, err), nil
		}
		return jsonResult(credentialMeta(m, "rotated"))

	case "set_min_version":
		m, err := c.changeKey(ctx, "crypto_key_min_version", id, "", in.MinVersion, func(ctx context.Context) (credential.Meta, error) {
			return c.Engine.SetCryptoMinVersion(ctx, id, in.MinVersion)
		})
		if err != nil {
			return keyOpFailure("set_min_version", in.Name, scope, err), nil
		}
		return jsonResult(credentialMeta(m, "min_version set"))

	case "delete_version":
		m, err := c.changeKey(ctx, "crypto_key_delete_version", id, "", in.Version, func(ctx context.Context) (credential.Meta, error) {
			return c.Engine.DeleteCryptoKeyVersion(ctx, id, in.Version)
		})
		if err != nil {
			return keyOpFailure("delete_version", in.Name, scope, err), nil
		}
		return jsonResult(credentialMeta(m, "version deleted"))

	case "export_key", "import_key":
		if callInRun(ctx) || !isOperatorAdmin(ctx) {
			return errPermission(in.Op+": only an operator, outside a run, moves a crypto key between deployments", ""), nil
		}
		if len(in.Passphrase) < 16 {
			return errValidation(in.Op+": passphrase must be at least 16 characters", ""), nil
		}
		if in.Op == "export_key" {
			// Changes nothing, but the key leaves: no record, no export.
			var blob string
			if _, err := c.changeKey(ctx, "crypto_key_export", id, "", 0, func(ctx context.Context) (m credential.Meta, err error) {
				blob, err = c.Engine.ExportCryptoKey(ctx, id, in.Passphrase)
				return m, err
			}); err != nil {
				return keyOpFailure("export_key", in.Name, scope, err), nil
			}
			return jsonResult(map[string]any{"name": in.Name, "scope": scope, "blob": blob})
		}
		if in.Blob == "" {
			return errValidation("import_key: blob is required", "Pass what export_key returned."), nil
		}
		// crypto.post_quantum does not refuse an import: a key of an old type
		// moves with the data it decrypts, and encrypting or signing with it is
		// refused where that is the policy.
		m, err := c.changeKey(ctx, "crypto_key_import", id, "", 0, func(ctx context.Context) (credential.Meta, error) {
			return c.Engine.ImportCryptoKey(ctx, id, in.Blob, in.Passphrase)
		})
		if err != nil {
			return keyOpFailure("import_key", in.Name, scope, err), nil
		}
		return jsonResult(credentialMeta(m, "imported"))
	}
	return errResult("unknown op"), nil
}

func (c *CredentialDef) putKey(ctx context.Context, action string, id credential.Identity, kt cryptoops.KeyType, material []byte, expires *time.Time) (tools.Result, error) {
	if !c.Engine.InlineEnabled() {
		return errResult("crypto keys need the inline credential store — the operator must set LOOMCYCLE_SECRET_KEY"), nil
	}
	if res, ok := c.refuseShadow(ctx, action, id); !ok {
		return res, nil
	}
	m, err := c.changeKey(ctx, action, id, string(kt), 1, func(ctx context.Context) (credential.Meta, error) {
		return c.Engine.PutCryptoKey(ctx, id, string(kt), material, expires)
	})
	if err != nil {
		return keyOpFailure(action, id.Name, id.Scope, err), nil
	}
	return jsonResult(c.newKeyMeta(m, kt))
}

// materialHint says what a value of key type kt may be. The parser's own error
// is not passed on, since it could describe the material.
func materialHint(kt cryptoops.KeyType) string {
	if kt.IsMLDSA() {
		return "Give the 32-byte seed as base64, or a PEM that holds only the seed. OpenSSL's default file also holds the expanded key; convert it with: openssl pkey -in key.pem -provparam ml-dsa.output_formats=seed-only"
	}
	return "Name its key_encoding, or generate a key instead."
}

// newKeyMeta is a new crypto key's result, with a warning when a quantum
// computer would break its type and there is another to use.
func (c *CredentialDef) newKeyMeta(m credential.Meta, kt cryptoops.KeyType) map[string]any {
	out := credentialMeta(m, "stored")
	if w := c.PostQuantum.warning(kt); w != "" {
		out["warning"] = w
	}
	return out
}

// refuseShadow refuses a crypto key under a name another scope this caller
// sees (its agent, its user, its tenant) already holds as a crypto key. Two
// holders make the bare name ambiguous for every run that sees both, so say
// so to the one creating the second. It is a courtesy, not the guard: other
// callers see other scopes, and resolution refuses an ambiguous name anyway.
// (An ordinary credential of the name does not count: resolution skips it.)
func (c *CredentialDef) refuseShadow(ctx context.Context, action string, id credential.Identity) (tools.Result, bool) {
	var others []credential.Identity
	if id.Scope != "agent" {
		if name := tools.AgentName(ctx); name != "" {
			others = append(others, credential.Identity{TenantID: id.TenantID, Scope: "agent", ScopeID: name, Name: id.Name})
		}
	}
	if id.Scope != "user" {
		if uid := tools.RunIdentity(ctx).UserID; uid != "" {
			others = append(others, credential.Identity{TenantID: id.TenantID, Scope: "user", ScopeID: uid, Name: id.Name})
		}
	}
	if id.Scope != "tenant" {
		others = append(others, credential.Identity{TenantID: id.TenantID, Scope: "tenant", Name: id.Name})
	}
	for _, o := range others {
		if m, err := c.Engine.Get(ctx, o); err == nil && m.Usage == credential.UsageCrypto {
			return errBusiness(fmt.Sprintf("%s: %q already names a crypto key in %s scope", action, id.Name, o.Scope),
				"Choose another name: with two keys of one name, every call that sees both must name the scope (key_scope)."), false
		}
	}
	return tools.Result{}, true
}

func parseExpiry(op, s string) (*time.Time, tools.Result, bool) {
	if s == "" {
		return nil, tools.Result{}, true
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, errValidation(op+": expires_at must be RFC3339 (e.g. 2026-12-31T00:00:00Z)", ""), false
	}
	return &t, tools.Result{}, true
}

// keyOpFailure classifies an engine refusal of a key operation.
func keyOpFailure(op, name, scope string, err error) tools.Result {
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf):
		return errNotFound(fmt.Sprintf("%s: no credential %q in %s scope", op, name, scope), "Check the name and scope with op list.")
	case errors.Is(err, credential.ErrKeyExists):
		return errBusiness(fmt.Sprintf("%s: %q already exists in %s scope", op, name, scope), "Use op rotate to add a version, or another name.")
	case errors.Is(err, credential.ErrKeyInUse):
		return errBusiness(fmt.Sprintf("%s: %q still protects data", op, name),
			"Rewrap what it encrypted, raise min_version past the versions you want to remove, then delete those versions.")
	case errors.Is(err, credential.ErrBadVersion):
		return errValidation(op+": "+err.Error(), "")
	case errors.Is(err, credential.ErrNotCryptoKey):
		return errValidation(fmt.Sprintf("%s: %q is not a crypto key", op, name), "")
	case errors.Is(err, credential.ErrExternalKey):
		return errBusiness(fmt.Sprintf("%s: %q is held in an external KMS", op, name),
			"Rotate and retire its versions in the KMS; delete removes only the reference.")
	case errors.Is(err, credential.ErrNoKey):
		return errBusiness(op+": inline credential storage is disabled", "The operator must set LOOMCYCLE_SECRET_KEY.")
	}
	return credentialWriteFailure(op, err)
}

// credentialWriteFailure is a failed credential write. One that lost every
// race with other writers stored nothing and may simply be sent again; so may
// one whose audit record could not be written, once it can be.
func credentialWriteFailure(op string, err error) tools.Result {
	if errors.Is(err, errAuditUnavailable) {
		res := tools.AuditUnavailable(op)
		if errors.Is(err, credential.ErrGrantRevoked) {
			res.Text = tools.AuditUnavailablePrefix + " " + op + ": the grant was revoked at the authorization server, but the audit record of the rest could not be written, so the credential here was not changed"
			res.Error.Description = "Only the revocation was done: the audit store could not record the rest. Retry later; an operator should check the audit store."
		}
		return res
	}
	msg := op + ": " + err.Error()
	if errors.Is(err, credential.ErrRowChanged) {
		return errTransient(msg, "Nothing was stored. Send the same operation again.")
	}
	return errFrom(msg, err)
}

// changeKey makes one change to a crypto key, recorded ahead (recorded).
// keyType is the type a refusal is recorded with, as far as it is known then,
// and version the one the change is about: 0 for the current one after it.
func (c *CredentialDef) changeKey(ctx context.Context, action string, id credential.Identity, keyType string, version int, change func(context.Context) (credential.Meta, error)) (credential.Meta, error) {
	return c.recorded(ctx, func(m credential.Meta) audit.Event {
		v := version
		if v == 0 {
			v = m.CurrentVersion
		}
		return keyEvent(ctx, action, id, m.KeyType, v)
	}, func(credential.Meta) (audit.Event, bool) {
		return refusedEvent(keyEvent(ctx, action, id, keyType, version)), true
	}, change)
}

// keyEvent is the audit record of one key-management operation.
func keyEvent(ctx context.Context, action string, id credential.Identity, keyType string, version int) audit.Event {
	ev := changeEvent(ctx, action, id)
	ev.CryptoScope, ev.CryptoKeyType, ev.CryptoVersion = id.Scope, keyType, version
	ev.CryptoRunID, ev.CryptoAgent = tools.RunID(ctx), tools.AgentName(ctx)
	return ev
}
