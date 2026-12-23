package builtin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/fence"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluid/media"
	"github.com/denn-gubsky/loomcycle/internal/fluid/shell"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// SurfaceSnapshotter draws a snapshot's bundle in a workspace's browser
// session and reads the pictures the bundle carries: the lifecycle
// manager. Tests stand in for it.
type SurfaceSnapshotter interface {
	SurfaceSnapshot(ctx context.Context, o lifecycle.Owner, name string, args workspace.SurfaceSnapshotArgs, bundle []byte) (workspace.SurfaceSnapshotResult, error)
	GetFileRow(ctx context.Context, r store.WorkspaceRow, args workspace.GetArgs, out io.Writer, maxBytes int64) (int64, error)
}

// snapshotEntry is the page's address in a snapshot: the shape the shell
// reads its own paths from. The driver answers every request itself, so no
// exposure has this id.
const snapshotEntry = "/v1/workspaces/exposures/snapshot/"

// snapshotNoticeKinds are the notices a snapshot returns (RFC IE §4.3);
// anything else the page reports is dropped.
var snapshotNoticeKinds = map[string]bool{"text_clipped": true, "overflow_x": true, "image_failed": true, "empty": true, "skipped": true, "below_fold": true, "effects_skipped": true}

const (
	maxSnapshotNotices = 50
	maxSnapshotErrors  = 10
)

// snapshotter is the worker a snapshot is drawn by.
func (s *Surface) snapshotter() SurfaceSnapshotter {
	if s.Snapshotter != nil {
		return s.Snapshotter
	}
	return s.Workspace.Manager
}

// snapshotSource is what a snapshot draws: the surface as stored, or a
// tree the call gives (RFC IE §4.10) with its own design and data.
type snapshotSource struct {
	tree   fluid.Tree
	data   fluid.Data
	design *fluid.DesignState
	given  bool // the call's tree: nothing stored, so no revisions
}

// storedSnapshotSource is the surface the workspace shows: its tree, data
// and design as stored.
func storedSnapshotSource(exp store.WorkspaceExposure, cur fluid.Tree) (snapshotSource, tools.Result, bool) {
	design, refusal, ok := readDesign(exp)
	if !ok {
		return snapshotSource{}, refusal, false
	}
	data, refusal, ok := readData(exp)
	if !ok {
		return snapshotSource{}, refusal, false
	}
	return snapshotSource{tree: cur, data: data, design: design}, tools.Result{}, true
}

// givenSnapshotSource is the call's tree, design and data, checked as
// render, design and data check them (RFC IE §4.10). Nothing of them is
// stored.
func (s *Surface) givenSnapshotSource(ctx context.Context, in surfaceInput) (snapshotSource, tools.Result, bool) {
	_, tree, refusal, ok := s.command(fluid.Tree{}, fluid.KindRender, in.Tree, nil, nil, nil)
	if !ok {
		return snapshotSource{}, refusal, false
	}
	// A given tree's store sources are pinned as a render's are, so the
	// bundle draws them; nothing refers to them after, and the idle sweep
	// collects them past the grace period.
	if refusal, ok := s.pin(ctx, tools.RunIdentity(ctx).TenantID, fluid.Tree{}, tree); !ok {
		return snapshotSource{}, refusal, false
	}
	rows, refusal, ok := s.readRows(ctx, fluid.Tree{}, tree, fluid.Data{})
	if !ok {
		return snapshotSource{}, refusal, false
	}
	src := snapshotSource{tree: tree, given: true}
	if len(in.Data) > 0 || len(rows.ops) > 0 {
		d, refusal, ok := s.nextData(fluid.Data{}, in.Data, rows)
		if !ok {
			return snapshotSource{}, refusal, false
		}
		src.data = d
	}
	if len(in.Design) > 0 {
		d, refusal, ok := s.newDesign(ctx, in.Design)
		if !ok {
			return snapshotSource{}, refusal, false
		}
		src.design = &d
	}
	if err := fluid.CheckThemeSwitches(tree, src.design); err != nil {
		return snapshotSource{}, designRefusal(err), false
	}
	return src, tools.Result{}, true
}

// snapshot draws a surface (RFC IE §4): the one as stored, or the call's
// tree, with the theme, colour scheme and locale the call names, in the
// workspace's browser session, and returns the picture and what the page
// noticed. Nothing of the surface changes.
func (s *Surface) snapshot(ctx context.Context, owner lifecycle.Owner, row store.WorkspaceRow, src snapshotSource, in surfaceInput) tools.Result {
	cfg := s.Config.Snapshot
	if !cfg.Enabled {
		return workspaceRefusal("snapshot_off", "this runtime does not let agents take snapshots of surfaces (workspace.surface.snapshot.enabled is off)")
	}
	args, refusal, ok := snapshotArgs(in, cfg.MaxHeightPx)
	if !ok {
		return refusal
	}
	target, refusal, ok := parseSnapshotStore(in.Store)
	if !ok {
		return refusal
	}
	cur, data, design := src.tree, src.data, src.design
	var as map[string]any
	if len(in.As) > 0 {
		// What one person sees (RFC IH D18): the tree filtered as the
		// route filters it for them (P2's visible_to), drawn, and its
		// actions held to that view.
		v, echo, refusal, ok := s.snapshotViewer(ctx, row, in)
		if !ok {
			return refusal
		}
		cur, as = fluid.VisibleTree(cur, v), echo
	}
	if in.Theme != "" {
		if design == nil {
			return workspaceRefusal("unknown_theme", "the surface has no design to draw a theme of")
		}
		if _, found := design.Resolved.Themes[in.Theme]; !found && in.Theme != fluid.ThemeAuto {
			return workspaceRefusal("unknown_theme", fmt.Sprintf("the surface's design has no theme %q", in.Theme))
		}
		d := *design
		d.Theme = in.Theme
		design = &d
	}
	steps, echo, err := parseSnapshotActions(in.Actions, cur, data)
	if err != nil {
		return workspaceRefusal("invalid_argument", err.Error())
	}
	if !s.shots.take(owner.RunID, time.Now(), cfg.MaxPerMinute) {
		return workspaceRefusal("rate_limited", fmt.Sprintf("a run takes at most %d snapshots a minute (workspace.surface.snapshot.max_per_minute)", cfg.MaxPerMinute))
	}
	if in.Locale != "" && !fluid.ValidLocale(in.Locale) {
		return workspaceRefusal("invalid_argument", fmt.Sprintf("locale is a BCP 47 tag of at most %d characters", fluid.MaxHostLocale))
	}
	host := map[string]any{"color_scheme": snapshotScheme(in.ColorScheme), "locale": s.snapshotLocale(ctx, row, in.Locale), "width": args.Width, "height": args.Height}
	bundle, err := s.snapshotBundle(ctx, row, cur, data, design, host, args.FullHeight, steps)
	if err != nil {
		return workspaceRefusal("too_large", err.Error())
	}
	res, err := s.snapshotter().SurfaceSnapshot(ctx, owner, row.Name, args, bundle)
	if err != nil {
		var oe *dispatch.OpError
		switch {
		case errors.Is(err, lifecycle.ErrNoSnapshot):
			return workspaceRefusal(workspace.ClassBrowserUnavailable, err.Error())
		case errors.As(err, &oe) && oe.Class == workspace.ClassBrowserBusy:
			return workspaceRefusal("busy", oe.Error())
		case errors.As(err, &oe) && oe.Class == workspace.ClassBrowserTimedOut:
			return workspaceRefusal("timeout", oe.Error())
		case errors.As(err, &oe) && oe.Class == workspace.ClassOutputTooLarge:
			return workspaceRefusal("too_large", fmt.Sprintf("the picture is over the %d MiB a snapshot may be; try a smaller viewport, scale 1 or no full_height", workspace.MaxScreenshotBytes>>20))
		}
		return workspaceError(err, row.Name)
	}
	sum := sha256.Sum256(res.PNG)
	notices, truncated := snapshotNotices(cur, echo, res.Report.Notices)
	out := map[string]any{
		"workspace": row.Name, "rev": cur.Rev, "data_rev": data.Rev,
		"width": res.Report.Width, "height": res.Report.Height, "scale": args.Scale,
		"bytes": len(res.PNG), "sha256": hex.EncodeToString(sum[:]), "media_type": "image/png",
		"notices": notices, "notices_truncated": truncated,
	}
	if as != nil {
		out["as"] = as
	}
	if src.given {
		// Nothing was stored: the tree has no revision of the surface's,
		// and the design and data none at all.
		out["rev"] = 0
		delete(out, "data_rev")
	}
	if design != nil {
		if !src.given {
			out["design_rev"] = design.Rev
		}
		out["theme"] = design.Theme
	}
	if target != nil {
		stored, storeErr := s.storeSnapshot(ctx, *target, res.PNG)
		if storeErr != nil {
			out["store_error"] = storeErr
		} else {
			out["stored"] = stored
		}
	}
	if errs := snapshotErrors(res.Report.Errors); errs != "" {
		out["errors"] = errs
	}
	if len(steps) > 0 {
		events, state := snapshotEvents(cur, data, res.Report.Posts)
		out["actions"] = snapshotActionsOut(echo, res.Report.Actions)
		out["events"] = events
		if state != nil {
			out["state"] = state
		}
		if len(res.Steps) > 0 {
			out["step_pictures"] = len(res.Steps)
		}
	}
	r := workspaceOK(out)
	if in.ToModel == nil || *in.ToModel {
		// The step pictures first, in the order taken, then the final one.
		for _, p := range res.Steps {
			r.Images = append(r.Images, tools.Image{Data: p})
		}
		r.Images = append(r.Images, tools.Image{Data: res.PNG})
	}
	return r
}

// snapshotArgs are the call's viewport, scale and height, defaulted and
// checked.
func snapshotArgs(in surfaceInput, maxHeight int) (workspace.SurfaceSnapshotArgs, tools.Result, bool) {
	w, h, err := workspace.ScreenshotViewport(in.Width, in.Height)
	if err != nil {
		return workspace.SurfaceSnapshotArgs{}, workspaceRefusal("invalid_argument", err.Error()), false
	}
	scale := in.Scale
	if scale == 0 {
		scale = 1
	}
	if in.ColorScheme != "" && in.ColorScheme != "light" && in.ColorScheme != "dark" {
		return workspace.SurfaceSnapshotArgs{}, workspaceRefusal("invalid_argument", "color_scheme is light or dark"), false
	}
	if maxHeight < h {
		maxHeight = h
	}
	a := workspace.SurfaceSnapshotArgs{Width: w, Height: h, Scale: scale, FullHeight: in.FullHeight, MaxHeight: maxHeight}
	if err := a.Check(); err != nil {
		return workspace.SurfaceSnapshotArgs{}, workspaceRefusal("invalid_argument", err.Error()), false
	}
	return a, tools.Result{}, true
}

func snapshotScheme(s string) string {
	if s == "dark" {
		return "dark"
	}
	return "light"
}

// snapshotLocale is the call's locale, else the person's last one (the
// surface's stored host context), else en.
func (s *Surface) snapshotLocale(ctx context.Context, row store.WorkspaceRow, asked string) string {
	if asked != "" {
		return asked
	}
	msgs, err := s.Store.ChannelPeek(ctx, row.TenantID, wsspec.StoredName(row.ID, fluid.ChannelState), store.MemoryScopeTenant, "", "", 50)
	if err == nil && len(msgs) > 0 {
		var st fluid.State
		if json.Unmarshal(msgs[len(msgs)-1].Payload, &st) == nil && st.Host != nil && st.Host.Locale != "" {
			return st.Host.Locale
		}
	}
	return "en"
}

// snapshotBundle is the page the worker draws (RFC IE §4.2): the shell's
// files with the surface's state as data in its page, the bundled fonts,
// the tenant faces its design pins (RFC HM Amendment 5 §A5.2, as fit),
// the pictures the tree shows (read by the ./_fluid/files/ rules, as many
// as fit), a map that has no tiles, and the intake's paths, which answer
// 204 and do nothing.
func (s *Surface) snapshotBundle(ctx context.Context, row store.WorkspaceRow, cur fluid.Tree, data fluid.Data, design *fluid.DesignState, host map[string]any, fullHeight bool, steps []workspace.SnapshotStep) ([]byte, error) {
	state := map[string]any{
		"tree":        map[string]any{"fluid": fluid.Version, "rev": cur.Rev, "tree": cur.Root, "closed": false},
		"data":        data,
		"host":        host,
		"full_height": fullHeight,
	}
	if design != nil {
		frame, err := fluid.DesignFrame(*design)
		if err != nil {
			return nil, err
		}
		state["design"] = json.RawMessage(frame)
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	page, err := shell.SnapshotPage(raw)
	if err != nil {
		return nil, err
	}
	b := workspace.SnapshotBundle{Entry: snapshotEntry, Files: map[string]workspace.SnapshotFile{}, Actions: steps}
	b.Files[snapshotEntry] = workspace.SnapshotFile{Headers: map[string]string{
		"Content-Type": "text/html; charset=utf-8", "Content-Security-Policy": shell.Policy,
		"Permissions-Policy": shell.PermissionsPolicy, "X-Content-Type-Options": "nosniff",
	}, Body: page}
	for _, name := range []string{"shell.js", "shell.css"} {
		body, ct, ok := shell.Asset("/" + name)
		if !ok {
			return nil, fmt.Errorf("the shell has no %s", name)
		}
		b.Files[snapshotEntry+name] = workspace.SnapshotFile{Headers: map[string]string{"Content-Type": ct, "X-Content-Type-Options": "nosniff"}, Body: body}
	}
	for _, name := range shell.FontNames() {
		body, ct, ok := shell.Font(name)
		if ok {
			b.Files[snapshotEntry+"_fluid/fonts/"+name] = workspace.SnapshotFile{Headers: map[string]string{"Content-Type": ct}, Body: body}
		}
	}
	b.Files[snapshotEntry+"_fluid/map"] = workspace.SnapshotFile{Headers: map[string]string{"Content-Type": "application/json"}, Body: []byte(`{"tiles":false}`)}
	for _, p := range []string{"_fluid/event", "_fluid/state", "_fluid/component-event", "_fluid/error"} {
		b.Posts = append(b.Posts, snapshotEntry+p)
	}
	// What the pictures may take: the bundle's bound, less what it holds
	// already, with room for base64 (4/3) and the JSON around it.
	room := int64(workspace.MaxSnapshotBundle)*3/4 - 64<<10
	for _, f := range b.Files {
		room -= int64(len(f.Body))
	}
	if design != nil {
		room = s.bundleTenantFonts(ctx, row, design.Resolved, b, room)
	}
	for _, rel := range fluid.PictureFiles(cur) {
		if !fluid.PicturePath(rel) || room <= 0 {
			continue
		}
		// Not min: a test file of this package declares its own, on ints.
		limit := int64(fluid.MaxPicture)
		if room < limit {
			limit = room
		}
		var buf bytes.Buffer
		n, err := s.snapshotter().GetFileRow(ctx, row, workspace.GetArgs{Path: rel}, &buf, limit)
		if err != nil {
			// A picture that cannot be read is one the page cannot show:
			// it notices image_failed, as the live page would show none.
			continue
		}
		room -= n
		ct := fluid.PictureTypes[strings.ToLower(path.Ext(rel))]
		b.Files[snapshotEntry+"_fluid/files/"+rel] = workspace.SnapshotFile{Headers: map[string]string{"Content-Type": ct, "X-Content-Type-Options": "nosniff"}, Body: buf.Bytes()}
	}
	room = s.bundleMedia(ctx, row, cur, b, room)
	s.bundleLotties(ctx, row, cur, b, room)
	out, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	if len(out) > workspace.MaxSnapshotBundle {
		return nil, fmt.Errorf("the surface's page is over the %d MiB a snapshot may send", workspace.MaxSnapshotBundle>>20)
	}
	return out, nil
}

// snapshotMediaStore reads a tenant's pinned media for a snapshot's bundle
// (RFC IR §10).
type snapshotMediaStore interface {
	SurfaceMediaGet(ctx context.Context, tenantID, sha256 string) (store.SurfaceMedia, error)
}

// bundleMedia adds the pinned media the tree shows to b, at the paths the
// page loads them from, as many as fit in room, and returns the room left.
// They are read in the workspace's own tenant; one that is not there or
// does not fit is left out, and the page notices image_failed, as the live
// page would show none.
func (s *Surface) bundleMedia(ctx context.Context, row store.WorkspaceRow, t fluid.Tree, b workspace.SnapshotBundle, room int64) int64 {
	ms, ok := s.Store.(snapshotMediaStore)
	if !ok {
		return room
	}
	for _, sha := range fluid.PictureMedia(t) {
		if room <= 0 {
			break
		}
		m, err := ms.SurfaceMediaGet(ctx, row.TenantID, sha)
		if err != nil || int64(len(m.Data)) > room || !strings.HasPrefix(m.MediaType, "image/") {
			continue
		}
		room -= int64(len(m.Data))
		b.Files[snapshotEntry+"_fluid/media/"+sha] = workspace.SnapshotFile{Headers: map[string]string{"Content-Type": m.MediaType, "X-Content-Type-Options": "nosniff"}, Body: m.Data}
	}
	return room
}

// bundleLotties adds the tree's animations to b and, when it has any, the
// library that draws them: each as the live page would be given it.
func (s *Surface) bundleLotties(ctx context.Context, row store.WorkspaceRow, t fluid.Tree, b workspace.SnapshotBundle, room int64) {
	files, pinned := fluid.LottieFiles(t), fluid.LottieMedia(t)
	player, ct, _ := shell.Lottie(shell.LottiePlayer)
	if len(files)+len(pinned) == 0 || int64(len(player)) > room {
		return
	}
	add := func(at, ct string, body []byte) {
		if int64(len(body)) <= room {
			room -= int64(len(body))
			b.Files[snapshotEntry+at] = workspace.SnapshotFile{Headers: map[string]string{"Content-Type": ct, "X-Content-Type-Options": "nosniff"}, Body: body}
		}
	}
	add("_fluid/lottie/"+shell.LottiePlayer, ct, player)
	for _, rel := range files {
		var buf bytes.Buffer
		if !fluid.LottieFile(rel) {
			continue
		}
		if _, err := s.snapshotter().GetFileRow(ctx, row, workspace.GetArgs{Path: rel}, &buf, media.MaxLottieBytes); err != nil {
			continue
		}
		if _, clean, err := media.CheckLottie(buf.Bytes()); err == nil {
			add("_fluid/files/"+rel, media.TypeLottie, clean)
		}
	}
	ms, ok := s.Store.(snapshotMediaStore)
	for _, sha := range pinned {
		if !ok {
			return
		}
		if m, err := ms.SurfaceMediaGet(ctx, row.TenantID, sha); err == nil && m.MediaType == media.TypeLottie {
			add("_fluid/media/"+sha, media.TypeLottie, m.Data)
		}
	}
}

// snapshotFontStore reads a tenant's font face files for a snapshot's
// bundle (RFC HM Amendment 5 §A5.2).
type snapshotFontStore interface {
	FontFileGet(ctx context.Context, tenantID, sha256 string) (store.FontFile, error)
}

// bundleTenantFonts adds the tenant faces the design pins to b, at the paths
// the page loads them from, as many as fit in room, and returns the room
// left. Before the pictures, since a face draws every line of text. The
// files are read in the workspace's own tenant; a face that is not there or
// does not fit is left out, and the page draws that text by its fallback,
// as the live page would.
func (s *Surface) bundleTenantFonts(ctx context.Context, row store.WorkspaceRow, d fluid.ResolvedDesign, b workspace.SnapshotBundle, room int64) int64 {
	fs, ok := s.Store.(snapshotFontStore)
	if !ok {
		return room
	}
	for _, sha := range d.FontFiles() {
		f, err := fs.FontFileGet(ctx, row.TenantID, sha)
		if err != nil || int64(len(f.Data)) > room {
			continue
		}
		room -= int64(len(f.Data))
		b.Files[snapshotEntry+"_fluid/fonts/t/"+sha+".woff2"] = workspace.SnapshotFile{Headers: map[string]string{"Content-Type": "font/woff2", "X-Content-Type-Options": "nosniff"}, Body: f.Data}
	}
	return room
}

// snapshotNotices keeps of what the page reported only notices of a known
// kind about a node of the tree, or one a step named (a step before it may
// have drawn it), each once, at most maxSnapshotNotices.
func snapshotNotices(t fluid.Tree, steps []snapshotAction, in []workspace.SnapshotNotice) ([]map[string]string, bool) {
	ids := map[string]bool{}
	for _, id := range fluid.NodeIDs(t) {
		ids[id] = true
	}
	for _, a := range steps {
		if a.kind != "key" {
			ids[a.target] = true
		}
	}
	out := []map[string]string{}
	seen := map[string]bool{}
	for _, n := range in {
		key := n.Node + "\x00" + n.Kind
		if !snapshotNoticeKinds[n.Kind] || !ids[n.Node] || seen[key] {
			continue
		}
		if len(out) == maxSnapshotNotices {
			return out, true
		}
		seen[key] = true
		out = append(out, map[string]string{"node": n.Node, "kind": n.Kind})
	}
	// The core's own, from the tree: a video is drawn as its poster and
	// never played, so one without shows nothing of itself.
	for _, id := range fluid.VideosWithoutPoster(t) {
		if len(out) == maxSnapshotNotices {
			return out, true
		}
		out = append(out, map[string]string{"node": id, "kind": "media_poster_missing"})
	}
	return out, len(in) >= maxSnapshotNotices
}

// snapshotErrors is the page's errors as one block fenced as untrusted:
// what a page throws is built from the tree and the browser, never an
// instruction. At most maxSnapshotErrors, each cut to fluid.MaxErrorMessage
// characters; "" for none.
func snapshotErrors(errs []string) string {
	var lines []string
	for _, e := range errs {
		if len(lines) == maxSnapshotErrors {
			break
		}
		e = strings.ToValidUTF8(strings.TrimSpace(e), "")
		if e == "" {
			continue
		}
		if utf8.RuneCountInString(e) > fluid.MaxErrorMessage {
			e = string([]rune(e)[:fluid.MaxErrorMessage])
		}
		lines = append(lines, e)
	}
	if len(lines) == 0 {
		return ""
	}
	return fmt.Sprintf("<%s>\n%s\n</%s>", surfaceDataKind, fence.EscapeUntrusted(strings.Join(lines, "\n")), surfaceDataKind)
}

// shotRate is each run's snapshots in the last minute, on this replica.
type shotRate struct {
	mu   sync.Mutex
	runs map[string][]time.Time
}

// take spends one of run's snapshots at now, against limit a minute.
func (r *shotRate) take(run string, now time.Time, limit int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runs == nil {
		r.runs = map[string][]time.Time{}
	}
	if len(r.runs) > 4096 {
		for k, ts := range r.runs {
			if len(ts) == 0 || now.Sub(ts[len(ts)-1]) >= time.Minute {
				delete(r.runs, k)
			}
		}
	}
	keep := r.runs[run][:0]
	for _, t := range r.runs[run] {
		if now.Sub(t) < time.Minute {
			keep = append(keep, t)
		}
	}
	if len(keep) >= limit {
		r.runs[run] = keep
		return false
	}
	r.runs[run] = append(keep, now)
	return true
}

// snapshotViewer is the person a snapshot with as draws for (RFC IH D18):
// {role: owner|participant|viewer}, anyone in that role (the owner as the
// surface's user; a member role as no one in particular, so a node shown to
// one user or group is not drawn), or {member: <user id>}, a user who holds
// a role on the run's live surface now, with their groups. A viewer acts on
// nothing, so a viewer's snapshot takes no actions. echo is what the answer
// reports as as.
func (s *Surface) snapshotViewer(ctx context.Context, row store.WorkspaceRow, in surfaceInput) (fluid.Viewer, map[string]any, tools.Result, bool) {
	var as struct {
		Role   string `json:"role"`
		Member string `json:"member"`
	}
	dec := json.NewDecoder(bytes.NewReader(in.As))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&as); err != nil || (as.Role == "") == (as.Member == "") {
		return fluid.Viewer{}, nil, workspaceRefusal("invalid_argument", "as is {role: owner|participant|viewer} or {member: <user id>}"), false
	}
	v := fluid.Viewer{Role: as.Role}
	echo := map[string]any{"role": as.Role}
	switch {
	case as.Member != "":
		exp, ok, err := s.liveSurface(ctx, row)
		if err != nil {
			return v, nil, workspaceError(err, row.Name), false
		}
		if !ok {
			return v, nil, workspaceRefusal("not_found", fmt.Sprintf("workspace %q shows no surface whose member to draw for", row.Name)), false
		}
		role, err := s.Workspace.Manager.SurfacePersonRole(ctx, exp, as.Member)
		if err != nil {
			return v, nil, workspaceError(err, row.Name), false
		}
		if role == "" {
			return v, nil, workspaceRefusal("not_a_member", fmt.Sprintf("%q holds no role on the surface now", as.Member)), false
		}
		groups, err := s.Workspace.Manager.SurfacePersonGroups(ctx, exp, as.Member)
		if err != nil {
			// Closed, as the route is: a group-only node is not drawn.
			groups = nil
		}
		v = fluid.Viewer{Subject: as.Member, Role: role, Groups: groups}
		echo = map[string]any{"member": as.Member, "role": role}
	case as.Role == fluid.RoleOwner:
		v.Subject = row.UserID
	case as.Role != fluid.RoleParticipant && as.Role != fluid.RoleViewer:
		return v, nil, workspaceRefusal("invalid_argument", "as.role is owner, participant or viewer"), false
	}
	if v.Role == fluid.RoleViewer && len(in.Actions) > 0 {
		return v, nil, workspaceRefusal("invalid_argument", "a viewer acts on nothing: take a viewer's snapshot without actions"), false
	}
	return v, echo, tools.Result{}, true
}
