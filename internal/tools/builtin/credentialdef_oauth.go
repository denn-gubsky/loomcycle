package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// OAuth credentials (RFC GB) are credentials with usage "oauth": the config
// of a connection to an OAuth authorization server, which its owner connects
// through the device grant or (a static client, RFC IM) the authorization
// code grant, and other config names as $oauth:<name>.
//
// Who may do what:
//   - Creating, connecting, checking and disconnecting one happen outside a
//     run: a connect needs a person to approve it, and a model must not
//     point a credential at a server of its choosing.
//   - Tenant scope: an operator, or a principal with substrate:tenant.
//     User scope: the caller's own (resolveScope stamps their subject; an
//     isolated user is pinned to it by the transport). Agent scope: an
//     operator only.

// oauthInput is the oauth object of a create with usage oauth.
type oauthInput struct {
	Resource string `json:"resource"`
	Issuer   string `json:"issuer"`
	Client   struct {
		Registration      string `json:"registration"`
		TokenEndpointAuth string `json:"token_endpoint_auth"`
		ClientID          string `json:"client_id"`
		// ClientSecret is a static client's secret (RFC IM): write-only,
		// sealed at create, never returned.
		ClientSecret string `json:"client_secret"`
		Flow         string `json:"flow"`
	} `json:"client"`
	Scopes          []string          `json:"scopes"`
	AuthorizeParams map[string]string `json:"authorize_params"`
}

// oauthScopeAllowed refuses an OAuth credential op the caller may not make
// in scope.
func oauthScopeAllowed(ctx context.Context, op, scope string) (tools.Result, bool) {
	if callInRun(ctx) {
		return errPermission(fmt.Sprintf("%s: OAuth credentials are created, connected and disconnected outside a run", op),
			"Ask an operator or the credential's owner to do it from the Web UI, the API or the MCP server."), false
	}
	switch scope {
	case "user":
		return tools.Result{}, true
	case "tenant":
		if isOperatorAdmin(ctx) {
			return tools.Result{}, true
		}
		if p, ok := auth.PrincipalFromContext(ctx); ok && auth.HasScope(p.Scopes, auth.ScopeTenant) {
			return tools.Result{}, true
		}
		return errPermission(op+": a tenant OAuth credential is managed by a tenant operator",
			"Use scope user for your own connection."), false
	default:
		if isOperatorAdmin(ctx) {
			return tools.Result{}, true
		}
		return errPermission(op+": an agent OAuth credential is managed by an operator only",
			"Use scope user for your own connection."), false
	}
}

func (c *CredentialDef) execCreateOAuth(ctx context.Context, tenantID, scope, scopeID string, in credentialDefInput) (tools.Result, error) {
	if res, ok := oauthScopeAllowed(ctx, "create", scope); !ok {
		return res, nil
	}
	if !credNameRe.MatchString(in.Name) {
		return errResult("create: name must match ^[A-Za-z0-9_-]{1,128}$"), nil
	}
	if in.Value != "" || in.ExpiresAt != "" || in.Username != nil || in.KeyType != "" || len(in.External) > 0 {
		return errValidation("create: value, expires_at, username, key_type and external do not apply to an OAuth credential",
			"An OAuth credential holds no value of yours: connect it with oauth_connect_start."), nil
	}
	if in.Backend != "" && in.Backend != credential.BackendInline {
		return errValidation(fmt.Sprintf("create: backend %q is not one an OAuth credential can use", in.Backend), "Leave backend unset."), nil
	}
	if len(in.OAuth) == 0 {
		return errValidation("create: usage oauth needs an oauth object", `Pass oauth: {"resource": "https://…"}.`), nil
	}
	var oi oauthInput
	if err := json.Unmarshal(in.OAuth, &oi); err != nil {
		return errValidation("create: oauth is not a valid object", "See the oauth property's description."), nil
	}
	cfg := credential.OAuthConfig{Resource: oi.Resource, Issuer: oi.Issuer, Scopes: oi.Scopes, AuthorizeParams: oi.AuthorizeParams,
		Client: credential.OAuthClientConfig{Registration: oi.Client.Registration, TokenEndpointAuth: oi.Client.TokenEndpointAuth,
			ClientID: oi.Client.ClientID, Flow: oi.Client.Flow}}
	if cfg.Client.Registration == "" {
		cfg.Client.Registration = credential.OAuthRegistrationDynamic
	}
	if cfg.Client.TokenEndpointAuth == "" {
		cfg.Client.TokenEndpointAuth = credential.OAuthAuthNone
		// A static client given a secret is a confidential one: post the
		// secret in the token request body, which every server takes
		// (Google's own default).
		if cfg.Client.Registration == credential.OAuthRegistrationStatic && oi.Client.ClientSecret != "" {
			cfg.Client.TokenEndpointAuth = credential.OAuthAuthClientSecretPost
		}
	}
	if !c.Engine.InlineEnabled() {
		return errResult("create: inline credential storage is disabled — the operator must set LOOMCYCLE_SECRET_KEY"), nil
	}
	allowed, uerr := c.Engine.NormalizeAllowedURLs(in.AllowedURLs)
	if uerr != nil {
		return errResult("create: " + uerr.Error()), nil
	}
	id := credential.Identity{TenantID: tenantID, Scope: scope, ScopeID: scopeID, Name: in.Name}
	meta, err := c.changeOAuth(ctx, "oauth_create", id, cfg.Issuer, func(ctx context.Context) (credential.Meta, error) {
		return c.Engine.PutOAuth(ctx, id, cfg, allowed, oi.Client.ClientSecret)
	})
	if errors.Is(err, errAuditUnavailable) {
		return tools.AuditUnavailable("create"), nil
	}
	if err != nil {
		return errResult("create: " + err.Error()), nil
	}
	out := credentialMeta(meta, "stored")
	c.addRedirectURI(out, meta)
	return jsonResult(out)
}

func (c *CredentialDef) execOAuthOp(ctx context.Context, tenantID, scope, scopeID string, in credentialDefInput) (tools.Result, error) {
	if res, ok := oauthScopeAllowed(ctx, in.Op, scope); !ok {
		return res, nil
	}
	if !credNameRe.MatchString(in.Name) {
		return errResult(in.Op + ": name must match ^[A-Za-z0-9_-]{1,128}$"), nil
	}
	if c.OAuth == nil {
		return errResult(in.Op + ": OAuth credentials are not available on this server"), nil
	}
	id := credential.Identity{TenantID: tenantID, Scope: scope, ScopeID: scopeID, Name: in.Name}
	switch in.Op {
	case "oauth_connect_start":
		var start credential.OAuthConnectStart
		_, err := c.changeOAuth(ctx, "oauth_connect_start", id, "", func(ctx context.Context) (m credential.Meta, err error) {
			start, err = c.OAuth.ConnectStart(ctx, id, connectRequest(ctx, in.Flow))
			return m, err
		})
		if err != nil {
			return oauthOpErr(in.Op, in.Name, scope, err), nil
		}
		if start.Flow == credential.OAuthFlowCode {
			return jsonResult(map[string]any{
				"name": in.Name, "scope": scope, "status": credential.OAuthPendingConnect, "flow": start.Flow,
				"authorization_url": start.AuthorizationURL, "expires_in": start.ExpiresIn,
				"redirect_uri": c.OAuth.RedirectURI(),
				"next":         "Open authorization_url in a browser signed in to the loomcycle Web UI as you, and approve; on the page loomcycle then shows, confirm. Then check with oauth_connect_status.",
			})
		}
		out := map[string]any{"flow": start.Flow,
			"name": in.Name, "scope": scope, "status": credential.OAuthPendingConnect,
			"user_code": start.UserCode, "verification_uri": start.VerificationURI,
			"expires_in": start.ExpiresIn, "interval": start.Interval,
			"next": "Open verification_uri, enter user_code and approve; then check with oauth_connect_status.",
		}
		if start.VerificationURIComplete != "" {
			out["verification_uri_complete"] = start.VerificationURIComplete
		}
		return jsonResult(out)
	case "oauth_connect_status":
		meta, err := c.OAuth.ConnectStatus(ctx, id)
		if err != nil {
			return oauthOpErr(in.Op, in.Name, scope, err), nil
		}
		out := credentialMeta(meta, "")
		c.addRedirectURI(out, meta)
		return jsonResult(out)
	default: // oauth_disconnect
		meta, err := c.changeOAuth(ctx, "oauth_disconnect", id, "", func(ctx context.Context) (credential.Meta, error) {
			return c.OAuth.Disconnect(ctx, id)
		})
		if err != nil {
			return oauthOpErr(in.Op, in.Name, scope, err), nil
		}
		return jsonResult(credentialMeta(meta, ""))
	}
}

// oauthOpErr renders an OAuth op's failure. The engine's and the manager's
// errors carry no token text (they quote at most an authorization server's
// error code and a scrubbed description).
func oauthOpErr(op, name, scope string, err error) tools.Result {
	var nf *store.ErrNotFound
	switch {
	case errors.Is(err, errAuditUnavailable):
		return tools.AuditUnavailable(op)
	case errors.As(err, &nf):
		return errNotFound(fmt.Sprintf("%s: no credential %q in %s scope", op, name, scope), "Create it first with usage oauth.")
	case errors.Is(err, credential.ErrNotOAuth):
		return errValidation(op+": "+err.Error(), "These ops apply to a credential created with usage oauth.")
	}
	return errResult(op + ": " + err.Error())
}

// connectRequest asks for a connect by flow, naming the authenticated
// principal who makes this call. Only the principal (never the run's
// caller-supplied user id): a code flow's callback is accepted only from
// that principal's Web UI session, so the starter must be one a session can
// be. Without one a code flow is refused (ErrOAuthCodeNoStarter).
func connectRequest(ctx context.Context, flow string) credential.OAuthConnectRequest {
	req := credential.OAuthConnectRequest{Flow: flow}
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		req.StartedTenant, req.StartedBy = p.TenantID, p.Subject
	}
	return req
}

// addRedirectURI adds the code flow's redirect URI to a static OAuth
// credential's oauth block, for its owner to register with the
// authorization server (RFC IM §3.3). Nothing when the deployment names no
// public URL.
func (c *CredentialDef) addRedirectURI(m map[string]any, meta credential.Meta) {
	if c.OAuth == nil || meta.OAuth == nil || meta.OAuth.Config.Client.Registration != credential.OAuthRegistrationStatic {
		return
	}
	oa, ok := m["oauth"].(map[string]any)
	if !ok {
		return
	}
	if u := c.OAuth.RedirectURI(); u != "" {
		oa["redirect_uri"] = u
	}
}

// changeOAuth makes one change to an OAuth credential, recorded ahead
// (recorded). issuer is the authorization server, where the caller named it.
func (c *CredentialDef) changeOAuth(ctx context.Context, action string, id credential.Identity, issuer string, change func(context.Context) (credential.Meta, error)) (credential.Meta, error) {
	return c.recorded(ctx, func(m credential.Meta) audit.Event {
		flow := ""
		if action == "oauth_connect_start" && m.OAuth != nil {
			flow = m.OAuth.Config.Client.Flow
		}
		return oauthEvent(ctx, action, id, issuer, flow)
	}, func(credential.Meta) (audit.Event, bool) {
		return refusedEvent(oauthEvent(ctx, action, id, issuer, "")), true
	}, change)
}

// oauthEvent is the audit record of an OAuth credential op by the caller.
func oauthEvent(ctx context.Context, action string, id credential.Identity, issuer, flow string) audit.Event {
	ev := changeEvent(ctx, action, id)
	ev.OAuthScope, ev.OAuthIssuer, ev.OAuthFlow = id.Scope, issuer, flow
	if id.Scope == "user" {
		ev.TargetSubject = id.ScopeID
	}
	return ev
}

// oauthMetaFields renders an OAuth credential's config and status — never
// a token, a device code or a client secret (the meta holds none: a static
// client's secret is sealed, and only its id is in the config).
func oauthMetaFields(m map[string]any, o *credential.OAuthMeta) {
	oa := map[string]any{
		"resource":     o.Config.Resource,
		"registration": o.Config.Client.Registration,
		"state":        o.Status.State,
	}
	if o.Config.Issuer != "" {
		oa["issuer"] = o.Config.Issuer
	}
	if len(o.Config.Scopes) > 0 {
		oa["scopes"] = o.Config.Scopes
	}
	if o.Config.Client.TokenEndpointAuth != "" {
		oa["token_endpoint_auth"] = o.Config.Client.TokenEndpointAuth
	}
	if o.Config.Client.ClientID != "" {
		oa["client_id"] = o.Config.Client.ClientID
	}
	if o.Config.Client.Flow != "" {
		oa["flow"] = o.Config.Client.Flow
	}
	if len(o.Config.AuthorizeParams) > 0 {
		oa["authorize_params"] = o.Config.AuthorizeParams
	}
	if o.Status.ConnectedAs != "" {
		oa["connected_as"] = o.Status.ConnectedAs
	}
	if o.Status.ConnectedAt != nil {
		oa["connected_at"] = *o.Status.ConnectedAt
	}
	if o.Status.LastRefreshAt != nil {
		oa["last_refresh_at"] = *o.Status.LastRefreshAt
	}
	if o.Status.AccessExpiresAt != nil {
		oa["access_expires_at"] = *o.Status.AccessExpiresAt
	}
	if o.Status.LastError != "" {
		oa["last_error"] = o.Status.LastError
	}
	m["oauth"] = oa
}
