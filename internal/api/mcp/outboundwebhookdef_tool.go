package mcp

import loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"

// outboundWebhookDefToolDescriptor is the tools/list entry of the MCP twin of
// POST /v1/_outboundwebhookdef: a tenant's outbound webhook definitions. Its
// own file, like egressroutedef's, so the base table stays in its length
// budget. Model-visible text: no design-document letters.
func outboundWebhookDefToolDescriptor() loommcp.ToolDescriptor {
	return loommcp.ToolDescriptor{
		Name:        "outboundwebhookdef",
		Description: "Write the OUTBOUND WEBHOOKS your tenant's agents may call: remote endpoints an agent reaches through its Webhook tool, with a stored credential the agent never sees. Ops: create, fork, get, list, promote, retire, delete. A definition is a name and a whole definition object: an https url (a path segment may be a placeholder {name}), method (POST by default), auth {kind: bearer|basic|header|none, credential: \"$cred:<name>\", header}, fixed headers, an optional signing_secret (\"$cred:<name>\"), the params a caller may fill, an optional body_schema, modes (call, send), limits and enabled. Where the URL itself is the secret (a Teams workflow, a Slack or Discord incoming webhook), url is only its public start and url_credential (\"$cred:<name>\") names the credential whose value is the whole URL; no params or placeholders with it. level is tenant (default) or user with user_id: a run resolves a name at its user's level first, then the tenant's. Every credential named, the signing secret included, must be restricted (allowed_urls) to URLs covering the url; a literal secret is refused. Versions: create starts a name, fork writes the next version, both make it active unless promote is false. Needs substrate:tenant, and no agent can call it. Do NOT use it to RECEIVE deliveries from outside — that is webhookdef. Do NOT use it for a route a workspace script reaches the network through — that is egressroutedef.",
		InputSchema: builtinSchema("outboundwebhookdef"),
	}
}
