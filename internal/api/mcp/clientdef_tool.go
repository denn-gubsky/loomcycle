package mcp

import (
	"encoding/json"

	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// clientDefToolName is the MCP twin of POST /v1/_clientdef: the apps (OAuth
// clients) that sign people in through this server's gates.
const clientDefToolName = "clientdef"

// clientDefToolDescriptor is its tools/list entry. Model-visible text: no
// design-document letters.
func clientDefToolDescriptor() loommcp.ToolDescriptor {
	return loommcp.ToolDescriptor{
		Name: clientDefToolName,
		Description: "Register the APPS that sign people in through this server's own sign-in page — OAuth clients such as the loomboard web, extension or desktop app. " +
			"Ops: create, update, get, list, retire, verify, rotate_secret. A client is a name (its client_id) and a client object: kind public (no secret; PKCE is required) " +
			"or confidential (a server-side app: create returns a generated client_secret ONCE, only its hash is kept; rotate_secret returns a new one and keeps the old working for overlap, default 24h, at most 30d, 0 ends it at once), " +
			"redirect_uris (https with a host, http only to 127.0.0.1 or [::1] on any port, or an app's private-use scheme; matched exactly, never a wildcard or fragment), " +
			"allowed_origins for browser calls to the token endpoint, access_token_ttl, refresh {idle, absolute}, restrictions every token of the app carries, " +
			"and allowed_gates (omit for every gate; else only sign-ins through these gates become codes for the app, and an authorize gate hint may start only these). " +
			"oidc: true makes the app an OpenID Connect relying party (a forge, say): its sign-ins get an id_token and an access token good only for userinfo, never this server's API token, and a refresh token only with the offline_access scope; " +
			"oidc_groups adds the person's groups to the token, and oidc_email_gates names the sign-in gates whose verified address may fill email (omit for every gate), and oidc_fallback_email fills email, when there is none, with the git.author fallback address marked email_verified false. OpenID Connect needs LOOMCYCLE_PUBLIC_URL and LOOMCYCLE_SECRET_KEY on the server. " +
			"A redirect URI decides where a person's sign-in code goes, so register only addresses the app really owns. " +
			"Needs substrate:tenant: a tenant operator registers apps for its own tenant only, and such an app signs in only that tenant's people; an admin may register for any tenant, or for every tenant by leaving tenant empty. " +
			"Clients declared in the server's config are listed read-only and cannot be changed or retired here. update writes a new version and voids the app's unused sign-in codes; retire ends every sign-in made through the app at once. " +
			"Every write is audited with its author. Do NOT use it to sign anyone in: people sign in through the app, which sends them to this server.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "op":             {"type": "string", "enum": ["create", "update", "get", "list", "retire", "verify", "rotate_secret"], "description": "Operation to perform."},
    "name":           {"type": "string", "description": "The client's id (create, update, get, retire, verify, rotate_secret): lowercase letters, digits, - and _."},
    "def_id":         {"type": "string", "description": "get: one stored version by its id instead of the name."},
    "client": {
      "type": "object",
      "description": "create / update: the client.",
      "properties": {
        "kind":             {"type": "string", "enum": ["public", "confidential"]},
        "label":            {"type": "string", "description": "The name the sign-in page shows."},
        "redirect_uris":    {"type": "array", "items": {"type": "string"}},
        "allowed_origins":  {"type": "array", "items": {"type": "string"}},
        "access_token_ttl": {"type": "string", "description": "A Go duration, e.g. 1h (default)."},
        "refresh":          {"type": "object", "properties": {"idle": {"type": "string"}, "absolute": {"type": "string"}}, "description": "Go durations or whole days (7d / 30d default)."},
        "restrictions":     {"type": "object", "description": "Narrows every token the app's sign-ins mint (agents, overrides, rate, retention)."},
        "allowed_gates":    {"type": "array", "items": {"type": "string"}, "minItems": 1, "description": "The sign-in gates the app accepts. Omit for every gate; an empty list is refused."},
        "oidc":             {"type": "boolean", "description": "OpenID Connect: an id_token and a userinfo-only access token instead of this server's API token."},
        "oidc_groups":      {"type": "boolean", "description": "With oidc: put the person's groups in the groups claim."},
        "oidc_email_gates": {"type": "array", "items": {"type": "string"}, "minItems": 1, "description": "With oidc: the sign-in gates whose verified address may fill email. Omit for every gate; an empty list is refused."},
        "oidc_fallback_email": {"type": "boolean", "description": "With oidc: with no verified address from those gates, fill email with the address commits name the person by (git.author), email_verified false."},
        "oidc_id_token_alg": {"type": "string", "enum": ["ES256", "ML-DSA-65"], "description": "With oidc: the algorithm that signs the id_token, ES256 (default) or ML-DSA-65, which a quantum computer could not forge. An ML-DSA-65 app must use the issuer <public url>/v1/_oauth/ml-dsa-65 and know the algorithm."}
      },
      "required": ["kind", "redirect_uris"]
    },
    "description":    {"type": "string", "description": "create / update: what the app is."},
    "tenant":         {"type": "string", "description": "Admin only. create: the tenant the app serves (empty = every tenant). list: show one tenant's apps."},
    "content_sha256": {"type": "string", "description": "verify: the hash to compare with the version in force."},
    "overlap":        {"type": "string", "description": "rotate_secret: how long the replaced secrets keep working, a Go duration or whole days (default 24h, at most 30d; 0 ends them at once)."}
  },
  "required": ["op"],
  "additionalProperties": false
}`),
	}
}
