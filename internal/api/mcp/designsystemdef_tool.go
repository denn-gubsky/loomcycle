package mcp

import loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"

// designSystemDefToolDescriptor is the tools/list entry of the MCP twin of
// POST /v1/_designsystemdef (RFC HM Amendment 4): a tenant's stored FluidUI
// design systems. Its own file, like clientdef's, so the base table stays in
// its length budget. Model-visible text: no design-document letters.
func designSystemDefToolDescriptor() loommcp.ToolDescriptor {
	return loommcp.ToolDescriptor{
		Name:        "designsystemdef",
		Description: "Store your tenant's own FluidUI DESIGN SYSTEMS: a brand defined once that every agent of the tenant names as a surface's design.system, as it names a built-in (loom, paper, slate, bloom, mono, clear). A design is a WHOLE design object (type, space, shape, motion, density, components, themes, default_theme), checked as a built-in is: typed tokens in range, colours parsed, every theme over the readable-contrast floor. Versioned like skilldef: create (promoted by default), fork (not promoted by default), get, list (no name: every design of the tenant), retire, promote; check validates a design and returns it resolved without storing it. A built-in's name cannot be taken. A surface keeps the design it resolved, so a new version reaches surfaces set after it. Confined to your own tenant, and to tenant operators: a member token will not see this tool. Do NOT use it to restyle one surface: that is a surface's design overrides.",
		InputSchema: builtinSchema("designsystemdef"),
	}
}
