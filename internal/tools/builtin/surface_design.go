package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A surface's design system and theme (RFC HM Amendment 4). The agent picks
// a built-in system on open or render or with op=design, overrides its
// tokens, and switches its theme with op=theme; op=designs lists what it may
// pick. The design is stored on the exposure with a revision of its own
// (§A4.10), so neither the tree's rev nor the data's moves with it, and the
// page's stream sends it as an "event: design" frame.

// SurfaceDesignStore reads the run tenant's stored design systems (RFC HM
// Amendment 4 §A4.9, DesignSystemDef). The Surface tool's store provides it
// in production; a store that does not leaves the built-ins alone.
type SurfaceDesignStore interface {
	DesignSystemDefGetActive(ctx context.Context, tenantID, name string) (store.DesignSystemDefRow, error)
	DesignSystemDefListActive(ctx context.Context, tenantID string) ([]store.DesignSystemDefRow, error)
}

// storedDesigns is the store's stored-design reader, nil when it has none.
func (s *Surface) storedDesigns() SurfaceDesignStore {
	ds, _ := s.Store.(SurfaceDesignStore)
	return ds
}

// storedDesignSummary is a stored design as op=designs lists it: marked
// stored, so the agent knows it is its tenant's own.
type storedDesignSummary struct {
	fluid.DesignSummary
	Stored  bool `json:"stored"`
	Version int  `json:"version"`
}

// designs is op=designs: the built-in systems and the run tenant's stored
// ones with their themes, and the tenant's font names (RFC HM D35), or one
// system whole when name is set, so the agent can read it before
// overriding. The tenant is the run's, never the input's.
func (s *Surface) designs(ctx context.Context, name string) tools.Result {
	tenant := tools.RunIdentity(ctx).TenantID
	if name != "" {
		if raw, ok := fluid.BuiltinDesign(name); ok {
			return workspaceOK(map[string]any{"design": json.RawMessage(raw)})
		}
		row, found, refusal := s.activeStoredDesign(ctx, tenant, name)
		if refusal != nil {
			return *refusal
		}
		if !found {
			return s.unknownSystem(ctx, tenant, name)
		}
		return workspaceOK(map[string]any{"design": json.RawMessage(row.Definition), "stored": true, "version": row.Version})
	}
	builtins, err := fluid.DesignSummaries()
	if err != nil {
		return workspaceRefusal("internal", "the built-in designs are unreadable: "+err.Error())
	}
	list := make([]any, 0, len(builtins))
	for _, b := range builtins {
		list = append(list, b)
	}
	if ds := s.storedDesigns(); ds != nil {
		rows, err := ds.DesignSystemDefListActive(ctx, tenant)
		if err != nil {
			return workspaceRefusal("internal", "the tenant's stored designs are unreadable: "+err.Error())
		}
		for _, row := range rows {
			sum, err := fluid.SummarizeStoredDesign(row.Name, row.Definition)
			if err != nil {
				continue // a stored body the checks now refuse is not offered
			}
			list = append(list, storedDesignSummary{DesignSummary: sum, Stored: true, Version: row.Version})
		}
	}
	fonts, err := s.tenantFonts(ctx, tenant)
	if err != nil {
		return workspaceRefusal("internal", "the tenant's fonts are unreadable: "+err.Error())
	}
	return workspaceOK(map[string]any{"designs": list, "fonts": fonts})
}

// activeStoredDesign is tenant's active version of name.
func (s *Surface) activeStoredDesign(ctx context.Context, tenant, name string) (store.DesignSystemDefRow, bool, *tools.Result) {
	ds := s.storedDesigns()
	if ds == nil {
		return store.DesignSystemDefRow{}, false, nil
	}
	row, err := ds.DesignSystemDefGetActive(ctx, tenant, name)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return store.DesignSystemDefRow{}, false, nil
		}
		r := workspaceRefusal("internal", "the tenant's stored designs are unreadable: "+err.Error())
		return store.DesignSystemDefRow{}, false, &r
	}
	return row, true, nil
}

// unknownSystem refuses name, listing the built-ins and the tenant's stored
// designs (§A4.3).
func (s *Surface) unknownSystem(ctx context.Context, tenant, name string) tools.Result {
	names := fluid.BuiltinDesignNames()
	if ds := s.storedDesigns(); ds != nil {
		if rows, err := ds.DesignSystemDefListActive(ctx, tenant); err == nil {
			for _, row := range rows {
				names = append(names, row.Name)
			}
		}
	}
	return workspaceRefusal(fluid.DesignCodeUnknownSystem, fmt.Sprintf("no design system %q: one of %s", name, strings.Join(names, ", ")))
}

// designRefusal answers a design the fluid package refused, under its code.
func designRefusal(err error) tools.Result {
	code := fluid.DesignErrorCode(err)
	if code == "" {
		code = fluid.DesignCodeInvalid
	}
	return workspaceRefusal(code, strings.TrimPrefix(err.Error(), fluid.ErrInvalid.Error()+": "))
}

// newDesign checks a design argument and resolves it: a built-in first,
// else the run tenant's active stored design of that name (§A4.9), with the
// overrides merged over either alike. The surface stores what this resolves,
// so a later version of the stored design never changes it.
func (s *Surface) newDesign(ctx context.Context, raw json.RawMessage) (fluid.DesignState, tools.Result, bool) {
	sel, err := fluid.ParseDesignSelection(raw)
	if err != nil {
		return fluid.DesignState{}, designRefusal(err), false
	}
	tenant := tools.RunIdentity(ctx).TenantID
	fonts := s.fontLookup(ctx, tenant)
	var d fluid.DesignState
	if fluid.IsBuiltinDesign(sel.System) {
		d, err = fluid.ResolveDesignWithFonts(sel, fonts)
	} else {
		row, found, refusal := s.activeStoredDesign(ctx, tenant, sel.System)
		if refusal != nil {
			return fluid.DesignState{}, *refusal, false
		}
		if !found {
			return fluid.DesignState{}, s.unknownSystem(ctx, tenant, sel.System), false
		}
		d, err = fluid.ResolveStoredDesignWithFonts(sel, row.Definition, fonts)
	}
	if fluid.IsFontLookupFault(err) {
		return fluid.DesignState{}, workspaceRefusal("internal", err.Error()), false
	}
	if err != nil {
		return fluid.DesignState{}, designRefusal(err), false
	}
	return d, tools.Result{}, true
}

// SurfaceFontStore reads the run tenant's fonts (RFC HM Amendment 5,
// FontDef) for a design's font:<name>. The Surface tool's store provides it
// in production; with a store that does not, every font:<name> is unknown.
type SurfaceFontStore interface {
	FontDefGetActive(ctx context.Context, tenantID, name string) (store.FontDefRow, error)
}

// SurfaceFontLister lists the run tenant's font names for op=designs (RFC
// HM D35). Kept apart from SurfaceFontStore so a store that resolves fonts
// but cannot list them still resolves them.
type SurfaceFontLister interface {
	FontDefListNames(ctx context.Context, tenantID string) ([]store.FontDefNameSummary, error)
}

// activeFont is tenant's active FontDef version called name. found is false
// when there is none (never stored, or retired); err is a store fault. The
// tenant is the caller's, from the run's identity: nothing the model sends
// names it, so another tenant's font never resolves or lists.
func activeFont(ctx context.Context, fs SurfaceFontStore, tenant, name string) (store.FontDefRow, fontDefBody, bool, error) {
	row, err := fs.FontDefGetActive(ctx, tenant, name)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return store.FontDefRow{}, fontDefBody{}, false, nil
		}
		return store.FontDefRow{}, fontDefBody{}, false, err
	}
	if row.Retired || row.TenantID != tenant {
		return store.FontDefRow{}, fontDefBody{}, false, nil
	}
	var body fontDefBody
	if err := json.Unmarshal(row.Definition, &body); err != nil {
		return store.FontDefRow{}, fontDefBody{}, false, fmt.Errorf("font %q's definition does not read: %w", name, err)
	}
	return row, body, true, nil
}

// fontLookup resolves a design's font:<name> to tenant's active FontDef of
// that name (§A5.2), through activeFont. A retired version is never
// active, so it is unknown too.
func (s *Surface) fontLookup(ctx context.Context, tenant string) fluid.FontLookup {
	fs, _ := s.Store.(SurfaceFontStore)
	return func(name string) (fluid.TenantFont, bool, error) {
		if fs == nil {
			return fluid.TenantFont{}, false, nil
		}
		row, body, found, err := activeFont(ctx, fs, tenant, name)
		if err != nil || !found {
			return fluid.TenantFont{}, false, err
		}
		f := fluid.TenantFont{Name: row.Name, Version: row.Version}
		for _, fc := range body.Faces {
			f.Faces = append(f.Faces, fluid.TenantFontFace{Weight: fc.Weight, Style: fc.Style, UnicodeRange: fc.UnicodeRange, SHA256: fc.SHA256})
		}
		return f, true, nil
	}
}

// tenantFontSummary is a font as op=designs lists it (RFC HM D35): the name
// a design takes as font:<name> and the display family. Never a version, a
// face or a hash: the agent names a font, it never reads one.
type tenantFontSummary struct {
	Name   string `json:"name"`
	Family string `json:"family,omitempty"`
}

// tenantFonts is tenant's fonts with an active version, by name, each read
// through activeFont as a design resolves it. An empty list, never nil,
// when the store keeps no fonts.
func (s *Surface) tenantFonts(ctx context.Context, tenant string) ([]tenantFontSummary, error) {
	out := []tenantFontSummary{}
	fl, _ := s.Store.(SurfaceFontLister)
	fs, _ := s.Store.(SurfaceFontStore)
	if fl == nil || fs == nil {
		return out, nil
	}
	names, err := fl.FontDefListNames(ctx, tenant)
	if err != nil {
		return nil, err
	}
	// One read per name: a tenant's fonts are written by its operators
	// alone, so they are few, and reading each as a design resolves it
	// keeps a single tenant check for both.
	for _, n := range names {
		if n.ActiveDefID == "" {
			continue
		}
		row, body, found, err := activeFont(ctx, fs, tenant, n.Name)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, tenantFontSummary{Name: row.Name, Family: body.Family})
		}
	}
	return out, nil
}

// readDesign is the exposure's design; nil when none is stored.
func readDesign(exp store.WorkspaceExposure) (*fluid.DesignState, tools.Result, bool) {
	if exp.FluidDesign == nil {
		return nil, tools.Result{}, true
	}
	d, err := fluid.ParseDesignState([]byte(*exp.FluidDesign))
	if err != nil {
		return nil, workspaceRefusal("internal", "the surface's stored design is unreadable: "+err.Error()), false
	}
	return &d, tools.Result{}, true
}

// writeDesign stores what next makes of the surface's current design (nil:
// none), by compare-and-set on the text it read. A write that lost re-reads
// the surface and applies again, as a data write does; a base_design_rev
// then fails as stale.
func (s *Surface) writeDesign(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, next func(*fluid.DesignState) (fluid.DesignState, tools.Result, bool)) (fluid.DesignState, tools.Result, bool) {
	for attempt := 1; ; attempt++ {
		cur, refusal, ok := readDesign(exp)
		if !ok {
			return fluid.DesignState{}, refusal, false
		}
		d, refusal, ok := next(cur)
		if !ok {
			return fluid.DesignState{}, refusal, false
		}
		stored, _ := json.Marshal(d)
		text := string(stored)
		won, err := s.Store.WorkspaceExposureSetDesign(ctx, row.TenantID, exp.ID, exp.FluidDesign, &text)
		if err != nil {
			return fluid.DesignState{}, workspaceError(err, row.Name), false
		}
		if won {
			return d, tools.Result{}, true
		}
		if attempt >= surfaceDataAttempts {
			return fluid.DesignState{}, workspaceRefusal("conflict", "the surface's design kept changing while this write was made: retry"), false
		}
		again, live, err := s.liveSurface(ctx, row)
		if err != nil {
			return fluid.DesignState{}, workspaceError(err, row.Name), false
		}
		if !live || again.ID != exp.ID {
			return fluid.DesignState{}, workspaceRefusal("not_found", fmt.Sprintf("workspace %q no longer shows the surface this write was made for", row.Name)), false
		}
		exp = again
	}
}

// replaceDesign is the write of a whole design: open and render with a
// design, and op=design. It lands one revision above the stored one, so the
// page sees a replacement as a change even when the design is the same.
func (s *Surface) replaceDesign(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, d fluid.DesignState, baseRev *int) (fluid.DesignState, tools.Result, bool) {
	return s.writeDesign(ctx, row, exp, func(cur *fluid.DesignState) (fluid.DesignState, tools.Result, bool) {
		rev := 0
		if cur != nil {
			rev = cur.Rev
		}
		if baseRev != nil && *baseRev != rev {
			return fluid.DesignState{}, workspaceRefusal(fluid.DesignCodeStaleRev, fmt.Sprintf("base_design_rev %d is not the design's revision %d: read it again", *baseRev, rev)), false
		}
		next := d
		next.Rev, next.SetBy = rev+1, fluid.SetByAgent
		return next, tools.Result{}, true
	})
}

// design is op=design: the surface's design replaced whole.
func (s *Surface) design(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, in surfaceInput) tools.Result {
	if len(in.Design) == 0 {
		return workspaceRefusal("invalid_argument", "design needs design: {system, overrides?, theme?, blend_host?}")
	}
	d, refusal, ok := s.newDesign(ctx, in.Design)
	if !ok {
		return refusal
	}
	// The page's theme switches must still name themes the new design has.
	if exp.FluidTree != nil {
		if t, err := fluid.ParseTree([]byte(*exp.FluidTree)); err == nil {
			if err := fluid.CheckThemeSwitches(t, &d); err != nil {
				return designRefusal(err)
			}
		}
	}
	stored, refusal, ok := s.replaceDesign(ctx, row, exp, d, in.BaseDesignRev)
	if !ok {
		return refusal
	}
	return workspaceOK(designAnswer(row, stored))
}

// theme is op=theme: only the theme switched, the cheapest change of the
// page's look (§A4.3).
func (s *Surface) theme(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, in surfaceInput) tools.Result {
	if in.Theme == "" {
		return workspaceRefusal("invalid_argument", "theme needs theme: a theme of the surface's design, or auto")
	}
	stored, refusal, ok := s.writeDesign(ctx, row, exp, func(cur *fluid.DesignState) (fluid.DesignState, tools.Result, bool) {
		if cur == nil {
			return fluid.DesignState{}, workspaceRefusal(fluid.DesignCodeNoDesign, fmt.Sprintf(`workspace %q's surface has no design to switch the theme of: set one with op=design, e.g. {"system": "loom", "theme": %q}`, row.Name, in.Theme)), false
		}
		if in.BaseDesignRev != nil && *in.BaseDesignRev != cur.Rev {
			return fluid.DesignState{}, workspaceRefusal(fluid.DesignCodeStaleRev, fmt.Sprintf("base_design_rev %d is not the design's revision %d: read it again", *in.BaseDesignRev, cur.Rev)), false
		}
		next, err := cur.WithTheme(in.Theme, fluid.SetByAgent)
		if err != nil {
			return fluid.DesignState{}, designRefusal(err), false
		}
		return next, tools.Result{}, true
	})
	if !ok {
		return refusal
	}
	return workspaceOK(designAnswer(row, stored))
}

func designAnswer(row store.WorkspaceRow, d fluid.DesignState) map[string]any {
	return map[string]any{"workspace": row.Name, "design_rev": d.Rev, "system": d.System, "theme": d.Theme, "themes": d.Resolved.ThemeOrder}
}

// designState is the design block of op=state (§A4.3): what is set, and the
// theme drawn for the person's colour scheme as the page last reported it.
func designState(d *fluid.DesignState, host *fluid.Host) map[string]any {
	if d == nil {
		return nil
	}
	scheme := ""
	if host != nil {
		scheme = host.ColorScheme
	}
	drawn := d.ThemeFor(scheme)
	// The page says which theme it draws: under auto it also reads the
	// browser's prefers-contrast, which only it knows. Taken only when it
	// names a theme of this design and agrees with what is set.
	if host != nil && host.Theme != "" {
		if _, ok := d.Resolved.Themes[host.Theme]; ok && (d.Theme == fluid.ThemeAuto || d.Theme == host.Theme) {
			drawn = host.Theme
		}
	}
	out := map[string]any{
		"rev": d.Rev, "system": d.System, "theme": d.Theme, "theme_resolved": drawn,
		"set_by": d.SetBy, "themes": d.Resolved.ThemeOrder,
	}
	if t, ok := d.Resolved.Themes[drawn]; ok {
		out["scheme"] = t.Scheme
	}
	if d.BlendHost {
		out["blend_host"] = true
		if host != nil && len(host.BlendRejected) > 0 {
			out["host_blend_rejected"] = host.BlendRejected
		}
	}
	return out
}
