package mcp

import loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"

// fontDefToolDescriptor is the tools/list entry of the MCP twin of POST
// /v1/_fontdef (RFC HM Amendment 5): a tenant's own WOFF2 fonts. Its own
// file, like designsystemdef's, so the base table stays in its length budget.
// Model-visible text: no design-document letters.
func fontDefToolDescriptor() loommcp.ToolDescriptor {
	return loommcp.ToolDescriptor{
		Name:        "fontdef",
		Description: "Store your tenant's own FONTS for FluidUI surfaces: a WOFF2 family a design can name for a font role beside the bundled families. A font is a name (lower-case letters, digits and -, at most 40, never a bundled role's or family's), a family display name, a license (required, e.g. OFL-1.1; recorded, not judged) and 1 to 8 faces, each a weight 100-900, a style normal or italic, an optional CSS unicode_range, and the file as standard base64 (data) or, to reuse a face the tenant already stored, its sha256. WOFF2 only, at most 1 MiB a face and 32 MiB of font files a tenant; the core checks each file's WOFF2 header and table directory and never runs it. A request is bounded (4 MiB over MCP), so add faces beyond that with fork, naming the earlier faces by sha256. Versioned like designsystemdef: create (promoted by default), fork (not promoted by default; faces, family and license default to the parent's), get, list (no name: every font of the tenant and the bytes stored), retire, promote; face returns one stored face file as base64. Confined to your own tenant, and to tenant operators: a member token will not see this tool, and no agent can call it. Do NOT use it to change a surface's look or type scale: that is designsystemdef (a stored design) or a surface's design overrides.",
		InputSchema: builtinSchema("fontdef"),
	}
}
