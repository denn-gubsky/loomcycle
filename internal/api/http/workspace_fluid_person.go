package http

// workspace_fluid_person.go — what each person of a FluidUI surface sees and
// may do at once with the others (RFC IH P2: §6.4, §6.5, §6.7).
//
// One stored tree, filtered per person (visible_to, D8) before anything of
// it leaves the core and before a person's post is checked against it, so a
// hidden node is served to no one it is hidden from and answers an event
// exactly as a node the tree does not have (409 stale). A gesture marked
// exclusive or claim is held to the stored tree by compare-and-set just
// before it is published (fluidCommit).

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/fluideffects"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
)

// surfacePersonGroups reads a person's groups for a surface's visible_to:
// the lifecycle manager's, through its 30 s member cache.
type surfacePersonGroups interface {
	SurfacePersonGroups(ctx context.Context, e store.WorkspaceExposure, subject string) ([]string, error)
}

// fluidViewerOf is the request's person as surface e's visible_to reads
// them: the owner, or a member in the role the route admitted them in, with
// their groups when tree names a group. Groups that cannot be read are
// none: a group-only node is then hidden from them (closed, not open).
func fluidViewerOf(ctx context.Context, x *exposureHandler, e store.WorkspaceExposure, p auth.Principal, tree fluid.Tree) fluid.Viewer {
	return fluidViewerIn(ctx, x, e, p, fluid.NamesGroups(tree))
}

// fluidPlayFor is what of play the page of p on e is to play, given the
// surface's tree: none when the play is not for them or when it is their own
// gesture, else the effects on nodes they see.
func fluidPlayFor(ctx context.Context, x *exposureHandler, e store.WorkspaceExposure, p auth.Principal, t fluid.Tree, play fluideffects.Play) []fluid.Effect {
	if play.NotSubject != "" && play.NotSubject == p.Subject {
		return nil
	}
	groups := fluid.NamesGroups(t) || slices.ContainsFunc(play.To, func(e string) bool { return strings.HasPrefix(e, "group:") })
	v := fluidViewerIn(ctx, x, e, p, groups)
	if len(play.To) > 0 && !v.Among(play.To) {
		return nil
	}
	return fluid.ShownEffects(t, v, play.Effects)
}

// fluidViewerIn is p on surface e, with their groups read when groups.
func fluidViewerIn(ctx context.Context, x *exposureHandler, e store.WorkspaceExposure, p auth.Principal, groups bool) fluid.Viewer {
	v := fluid.Viewer{Subject: p.Subject, Role: fluid.RoleOwner}
	if e.IsMember() {
		v.Role = e.MemberRole
	}
	if !groups {
		return v
	}
	g, ok := x.x.(surfacePersonGroups)
	if !ok {
		return v
	}
	in, err := g.SurfacePersonGroups(ctx, e, p.Subject)
	if err != nil {
		slog.WarnContext(ctx, "fluid surface: a person's groups are unreadable; no group's node is shown to them", "exposure_id", e.ID, "err", err)
		return v
	}
	v.Groups = in
	return v
}

// fluidPersonalText is the stored tree as viewer v sees it, as text: the
// stored text itself when no node carries visible_to (the cheap path every
// tree without it takes), else the filtered tree. ok is false when the
// stored tree cannot be read, so nothing of it is served.
func fluidPersonalText(stored string, v fluid.Viewer) (string, bool) {
	if !strings.Contains(stored, fluid.PropVisibleTo) {
		return stored, true
	}
	t, err := fluid.ParseTree([]byte(stored))
	if err != nil {
		return "", false
	}
	b, err := json.Marshal(fluid.VisibleTree(t, v))
	if err != nil {
		return "", false
	}
	return string(b), true
}

// fluidNamesGroups reports whether stored tree text names a group in a
// visible_to: whether a viewer of it needs the person's groups read.
func fluidNamesGroups(stored string) bool {
	if !strings.Contains(stored, "group:") {
		return false
	}
	t, err := fluid.ParseTree([]byte(stored))
	return err == nil && fluid.NamesGroups(t)
}

// fluidViewKey tells what a stored tree shows one person apart from what
// it shows anyone: view is the JSON of the root as the person sees it,
// whole the JSON of the stored root. Neither holds the revision.
type fluidViewKey struct{ view, whole string }

// hiddenOnlyChange reports whether stored tree now moved, since the tree
// read before it (last), only what is hidden from the person: they see
// what they were last sent (sent), and the stored root is not the one read
// before. Comparing the root with the last one read, not the last one
// sent, keeps a hidden change taken back (the last hidden node removed)
// as hidden as the change was. A revision that changed no node at all (the
// agent sending the same tree again) is everyone's, so it is sent, as
// before visible_to existed.
func hiddenOnlyChange(sent, last, now fluidViewKey) bool {
	return now.view == sent.view && now.whole != last.whole
}

// fluidPersonalView is fluidPersonalText and the view's key. Two stored
// trees whose change was hidden from the person have the same view, so
// their stream sends nothing for it (a revision and a transition with no
// visible change would say that something they cannot see moved).
//
// Both forms of a tree are keyed the same way, by the JSON of the root the
// person sees: for a tree with no visible_to that is its whole root (no
// filter is run). Keying that form by its stored text instead, revision
// included, made adding a tree's first visible_to, or removing its last, a
// change the person could see: their exclusive gesture was refused and
// their stream sent a snapshot the moment the agent added the first node
// hidden from them.
func fluidPersonalView(stored string, v fluid.Viewer) (text string, key fluidViewKey, ok bool) {
	t, err := fluid.ParseTree([]byte(stored))
	if err != nil {
		return "", fluidViewKey{}, false
	}
	whole, err := json.Marshal(t.Root)
	if err != nil {
		return "", fluidViewKey{}, false
	}
	if !strings.Contains(stored, fluid.PropVisibleTo) {
		return stored, fluidViewKey{view: string(whole), whole: string(whole)}, true
	}
	view := fluid.VisibleTree(t, v)
	b, err := json.Marshal(view)
	if err != nil {
		return "", fluidViewKey{}, false
	}
	k, err := json.Marshal(view.Root)
	if err != nil {
		return "", fluidViewKey{}, false
	}
	return string(b), fluidViewKey{view: string(k), whole: string(whole)}, true
}

// fluidPersonalExposure is e with its tree as the request's person sees it:
// what every read path of the surface (the tree, pictures, component
// scripts) is answered from. ok is false when the stored tree is unreadable.
func fluidPersonalExposure(ctx context.Context, x *exposureHandler, e store.WorkspaceExposure, p auth.Principal) (store.WorkspaceExposure, bool) {
	if !strings.Contains(*e.FluidTree, fluid.PropVisibleTo) {
		return e, true
	}
	t, err := fluid.ParseTree([]byte(*e.FluidTree))
	if err != nil {
		return e, false
	}
	text, ok := fluidPersonalText(*e.FluidTree, fluidViewerOf(ctx, x, e, p, t))
	if !ok {
		return e, false
	}
	e.FluidTree = &text
	return e, true
}

// fluidDialogClosesStored reports whether a person's close of dialog node
// is written to the stored tree (D30): always on an owner-only surface; on
// a shared one only when the dialog is visible to one person alone, so a
// close by one of several who see it is their own page's (RFC IH D7).
func fluidDialogClosesStored(e store.WorkspaceExposure, person workspacelink.SurfacePerson, stored fluid.Tree, node string) bool {
	if person.Role == "" {
		return true
	}
	who, ok := fluid.OnePerson(stored, node)
	if !ok {
		return false
	}
	one := ""
	for _, w := range who {
		id := e.UserID
		if w != fluid.VisibleOwner {
			id = strings.TrimPrefix(w, "user:")
		}
		if one != "" && id != one {
			return false
		}
		one = id
	}
	return one != ""
}

// fluidGuardPrecheck refuses an exclusive or claim gesture the stored tree
// already refuses, before the link's gates spend anything on it: an
// exclusive one whose node changed after the revision the page drew (or
// that names none), a claim on a node someone holds: anyone's, the
// claimer's own included (RFC IH §6.7), until the agent changes the node.
// fluidCommit checks again by compare-and-set; this only answers early.
func fluidGuardPrecheck(stored fluid.Tree, m fluid.Message, g fluid.Guards) (workspacelink.Answer, bool) {
	if g.Exclusive && (m.SeenRev == nil || fluid.NodeChangedSince(stored, m.Node, *m.SeenRev)) {
		return fluidStale(), true
	}
	if g.Claim && fluid.ClaimedBy(stored, m.Node) != "" {
		return fluidClaimed(), true
	}
	return workspacelink.Answer{}, false
}

func fluidStale() workspacelink.Answer {
	return workspacelink.Refusal(http.StatusConflict, "stale", "the page shows an older revision of this node than the agent's; it reloads")
}

func fluidClaimed() workspacelink.Answer {
	// The same words to everyone, the claimer included (their own second
	// tap is refused too, RFC IH §6.7); who holds it is claimed_by's to show.
	return workspacelink.Refusal(http.StatusConflict, "claimed", "this has already been taken")
}

// fluidCommitTries bounds a guarded gesture's compare-and-set: each lost
// try reads the stored tree again. A tree moving that often is answered
// stale, and the page reloads.
const fluidCommitTries = 4

// exposureReader reads a surface's row again, as its owner.
type exposureReader interface {
	ExposureState(ctx context.Context, tenantID, userID, id string) (store.WorkspaceExposure, error)
}

// fluidCommit is an exclusive or claim gesture's write (RFC IH §6.7), with
// its prepared reaction (RFC HM Amendment 3) if it has one, run just before
// the event is published (workspacelink.BeforeWrite). Against the stored
// tree read afresh, it checks the node is still one the person sees, that
// an exclusive node has not changed since seen, and that a claimed one is
// free; then it writes the reaction and the claim in one compare-and-set.
// Anything refused, or a store that cannot be read or written, refuses the
// event: nothing is published (fail closed).
type fluidCommit struct {
	trees    fluidTreeWriter
	rows     exposureReader
	limits   fluid.Limits
	e        store.WorkspaceExposure
	viewer   fluid.Viewer
	msg      fluid.Message
	guards   fluid.Guards
	by       string
	now      func() time.Time
	from     string // the stored tree the event was checked against
	react    bool   // the entry prepares a reaction (or is a dialog's dismiss)
	closeDlg bool   // the reaction includes the core's close of a dialog (D30)
	// quiet is a reaction the person's view does not hold (its then named
	// what they cannot see): the answer says nothing of it.
	quiet bool

	reacted, claimed bool
	// wrote is the tree the commit stored, for release.
	wrote string
}

func (c *fluidCommit) apply(ctx context.Context) (workspacelink.Answer, bool) {
	if c.trees == nil || c.rows == nil {
		return workspacelink.Refusal(http.StatusServiceUnavailable, "unavailable", "the runtime cannot hold this gesture to the surface now; try again"), true
	}
	for range fluidCommitTries {
		cur, err := c.rows.ExposureState(ctx, c.e.TenantID, c.e.UserID, c.e.ID)
		if err != nil {
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				return fluidStale(), true
			}
			slog.WarnContext(ctx, "fluid surface: the stored tree is unreadable; a guarded gesture is refused", "exposure_id", c.e.ID, "err", err)
			return workspacelink.Refusal(http.StatusServiceUnavailable, "unavailable", "the runtime could not read the surface; try again"), true
		}
		if !cur.Live() || cur.FluidTree == nil {
			return fluidStale(), true
		}
		t, err := fluid.ParseTree([]byte(*cur.FluidTree))
		if err != nil {
			return workspacelink.Refusal(http.StatusServiceUnavailable, "unavailable", "the surface's tree is unreadable"), true
		}
		if a, refused := c.check(t); refused {
			return a, true
		}
		next, reacted := t, false
		if c.react {
			if !c.sameView(*cur.FluidTree) {
				// Another write moved what the person sees since the event
				// was checked: its reaction is skipped (Amendment 3), and an
				// exclusive gesture is refused instead (§6.7). A write only
				// of what is hidden from them moves nothing of theirs, and
				// the reaction applies to the tree as it is now.
				if c.guards.Exclusive {
					return fluidStale(), true
				}
			} else if r, ok, err := fluid.ReactAs(t, c.msg.Node, c.msg.Name, c.limits, c.closeDlg); err == nil && ok {
				next, reacted = r, true
			}
		}
		if c.guards.Claim {
			cl, err := fluid.Claim(next, c.msg.Node, c.by, c.now(), c.limits)
			switch {
			case errors.Is(err, fluid.ErrNoNode):
				// The reaction replaced or removed the node: a changed node
				// holds no claim, and the gesture is still the person's.
			case errors.Is(err, fluid.ErrClaimed):
				return fluidClaimed(), true
			case err != nil:
				// A fixed text: the tree's own sizes and bounds are the
				// agent's to read, not the person's.
				slog.WarnContext(ctx, "fluid surface: a claim does not fit the tree", "exposure_id", c.e.ID, "node", c.msg.Node, "err", err)
				return workspacelink.Refusal(http.StatusUnprocessableEntity, "invalid_event", "this cannot be taken now"), true
			default:
				next = cl
				c.claimed = true
			}
		}
		if !reacted && !c.claimed {
			// An exclusive gesture alone writes nothing: it is held to the
			// tree as read just now, its linearization point.
			return workspacelink.Answer{}, false
		}
		b, err := json.Marshal(next)
		if err != nil {
			return workspacelink.Refusal(http.StatusInternalServerError, "internal", "the surface's tree could not be encoded"), true
		}
		text := string(b)
		// Kept before the write: a write that answers an error may still
		// have committed, and then the claim's release (which reads the
		// stored tree again to decide) is what takes it back.
		c.wrote = text
		ok, err := c.trees.WorkspaceExposureSetTree(ctx, c.e.TenantID, c.e.ID, cur.FluidTree, &text)
		if err != nil {
			slog.WarnContext(ctx, "fluid surface: a guarded gesture's write failed; refused", "exposure_id", c.e.ID, "err", err)
			return workspacelink.Refusal(http.StatusServiceUnavailable, "unavailable", "the runtime could not keep this gesture; try again"), true
		}
		if ok {
			c.reacted = reacted
			return workspacelink.Answer{}, false
		}
		c.claimed, c.wrote = false, ""
	}
	return fluidStale(), true
}

// sameView reports whether stored tree cur shows the person what the tree
// the event was checked against did: the same view key (fluidPersonalView,
// as the stream compares it), whatever moved in what is hidden from them.
func (c *fluidCommit) sameView(cur string) bool {
	if cur == c.from {
		return true
	}
	_, now, ok1 := fluidPersonalView(cur, c.viewer)
	_, then, ok2 := fluidPersonalView(c.from, c.viewer)
	return ok1 && ok2 && now.view == then.view
}

// check holds the gesture to stored tree t: the node and its event still
// ones the person sees (else the same 409 stale as a node the tree lacks),
// with the entry's guards as stored now (the agent may have changed them),
// unchanged since what the page drew when exclusive, unclaimed (by anyone,
// the person included) when a claim.
func (c *fluidCommit) check(t fluid.Tree) (workspacelink.Answer, bool) {
	view := fluid.VisibleTree(t, c.viewer)
	if _, err := fluid.EventChannel(view, c.msg.Node, c.msg.Name); err != nil {
		return fluidStale(), true
	}
	c.guards = fluid.EventGuards(view, c.msg.Node, c.msg.Name)
	return fluidGuardPrecheck(t, c.msg, c.guards)
}

// release takes back the claim this commit stored when its event could not
// be published, so a failed publish does not leave the node taken by a
// gesture no one received: with nothing else to change the node, the claim
// would answer 409 claimed to everyone for good. Each try is a
// compare-and-set to the tree without the claim one revision up
// (fluid.Unclaim): first from the tree the commit wrote, then, when another
// write moved the tree or the write failed, from the tree as stored now,
// at most fluidCommitTries times in all. It stops, leaving the tree as it
// is, when the node no longer holds this commit's claim (the agent changed
// it, or it was released and claimed again: claimed_at differs). Every
// outcome is logged. A reaction written with the claim stays, as a
// reaction whose event failed always has: putting it back would reuse a
// revision pages have drawn.
//
// It runs under a context of its own: the publish's may be what ran out.
// One edge is accepted: a Writer.Write that answered an error after the
// store committed the event has the claim released though its event did
// reach the agent. The node is then free, and another person may claim it:
// the agent gets two take events for one node, the first person's and the
// next one's. That is rare (a write that errors yet commits), and the
// agent reads the second as it reads any take of a node it has not changed.
func (c *fluidCommit) release(ctx context.Context) {
	if !c.claimed || c.wrote == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fluidReactionTimeout)
	defer cancel()
	wrote, err := fluid.ParseTree([]byte(c.wrote))
	if err != nil {
		slog.WarnContext(ctx, "fluid surface: a claim whose event was not published could not be released", "exposure_id", c.e.ID, "node", c.msg.Node, "err", err)
		return
	}
	at := claimedAtOf(wrote, c.msg.Node)
	from := c.wrote
	var lastErr error
	for try := range fluidCommitTries {
		if try > 0 {
			if c.rows == nil {
				break
			}
			// A short random pause, so two releases racing the same
			// writer do not retry in lockstep.
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(rand.Int64N(int64(fluidReleaseJitter)))):
			}
			cur, err := c.rows.ExposureState(ctx, c.e.TenantID, c.e.UserID, c.e.ID)
			if err != nil {
				var nf *store.ErrNotFound
				if errors.As(err, &nf) {
					return
				}
				lastErr = err
				continue
			}
			if cur.FluidTree == nil {
				return
			}
			from = *cur.FluidTree
		}
		t, err := fluid.ParseTree([]byte(from))
		if err != nil {
			slog.WarnContext(ctx, "fluid surface: a claim whose event was not published could not be released", "exposure_id", c.e.ID, "node", c.msg.Node, "err", err)
			return
		}
		if fluid.ClaimedBy(t, c.msg.Node) != c.by || claimedAtOf(t, c.msg.Node) != at {
			slog.InfoContext(ctx, "fluid surface: the claim whose event was not published is gone already; nothing to release", "exposure_id", c.e.ID, "node", c.msg.Node)
			c.claimed = false
			return
		}
		if t, err = fluid.Unclaim(t, c.msg.Node, c.by); err != nil {
			slog.WarnContext(ctx, "fluid surface: a claim whose event was not published could not be released", "exposure_id", c.e.ID, "node", c.msg.Node, "err", err)
			return
		}
		b, err := json.Marshal(t)
		if err != nil {
			slog.WarnContext(ctx, "fluid surface: a claim whose event was not published could not be released", "exposure_id", c.e.ID, "node", c.msg.Node, "err", err)
			return
		}
		to := string(b)
		ok, err := c.trees.WorkspaceExposureSetTree(ctx, c.e.TenantID, c.e.ID, &from, &to)
		if err != nil {
			lastErr = err
			continue
		}
		if ok {
			slog.WarnContext(ctx, "fluid surface: a claim whose event was not published was released", "exposure_id", c.e.ID, "node", c.msg.Node)
			c.claimed = false
			return
		}
	}
	slog.WarnContext(ctx, "fluid surface: a claim whose event was not published could not be released; it stays until the agent changes the node", "exposure_id", c.e.ID, "node", c.msg.Node, "tries", fluidCommitTries, "err", lastErr)
}

// fluidReleaseJitter bounds the random pause between a release's tries.
const fluidReleaseJitter = 20 * time.Millisecond

// claimedAtOf is node's claimed_at in t, as stored: what tells this
// commit's claim from a later one by the same person. "" when t lacks node.
func claimedAtOf(t fluid.Tree, node string) string {
	n := fluid.FindNode(t, node)
	if n == nil {
		return ""
	}
	return string(n.Props[fluid.PropClaimedAt])
}

// answer adds what the commit did to the publish's answer: whether the
// reaction applied (as fluidReaction.answer) and whether the node is now
// the person's.
func (c *fluidCommit) answer(body []byte) []byte {
	if c.react && !c.quiet {
		v := "skipped"
		if c.reacted {
			v = "applied"
		}
		body = withAnswerField(body, "reaction", v)
	}
	if c.claimed {
		body = withAnswerField(body, "claim", "applied")
	}
	return body
}

// fluidMemberDesign is the design a member's page is sent (RFC IH D6): the
// stored one, with the theme the member last drew (their own state's
// host.theme) when the design has it, so their pick survives a reload. The
// owner's pick stays the stored one, and no member's pick is ever stored on
// the design. stored itself when there is nothing of theirs to lay over it.
func (s *Server) fluidMemberDesign(ctx context.Context, row store.WorkspaceRow, e store.WorkspaceExposure, subject string, stored *string) *string {
	if stored == nil || !e.IsMember() || s.fluidLink == nil {
		return stored
	}
	raw := s.fluidMemberStoredState(ctx, row, e.ID, subject)
	if raw == nil {
		return stored
	}
	var st fluid.State
	if json.Unmarshal(raw, &st) != nil || st.Host == nil || st.Host.Theme == "" {
		return stored
	}
	d, err := fluid.ParseDesignState([]byte(*stored))
	if err != nil || d.Theme == st.Host.Theme {
		return stored
	}
	if _, ok := d.Resolved.Themes[st.Host.Theme]; !ok {
		return stored
	}
	d.Theme, d.SetBy = st.Host.Theme, fluid.SetByPerson
	b, err := json.Marshal(d)
	if err != nil {
		return stored
	}
	text := string(b)
	return &text
}
