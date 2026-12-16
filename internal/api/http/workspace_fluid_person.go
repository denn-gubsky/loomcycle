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
	"net/http"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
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
	v := fluid.Viewer{Subject: p.Subject, Role: fluid.RoleOwner}
	if e.IsMember() {
		v.Role = e.MemberRole
	}
	if !fluid.NamesGroups(tree) {
		return v
	}
	g, ok := x.x.(surfacePersonGroups)
	if !ok {
		return v
	}
	groups, err := g.SurfacePersonGroups(ctx, e, p.Subject)
	if err != nil {
		slog.WarnContext(ctx, "fluid surface: a person's groups are unreadable; no group's node is shown to them", "exposure_id", e.ID, "err", err)
		return v
	}
	v.Groups = groups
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
// that names none), a claim on a node someone holds. fluidCommit checks
// again by compare-and-set; this only answers early.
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
	return workspacelink.Refusal(http.StatusConflict, "claimed", "someone else has taken this")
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

	reacted, claimed bool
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
			if *cur.FluidTree != c.from {
				// Another write moved the tree since the event was checked:
				// its reaction is skipped (Amendment 3), and an exclusive
				// gesture is refused instead (§6.7).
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
				return workspacelink.Refusal(http.StatusUnprocessableEntity, "invalid_event", "the node cannot be claimed: "+err.Error()), true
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
		ok, err := c.trees.WorkspaceExposureSetTree(ctx, c.e.TenantID, c.e.ID, cur.FluidTree, &text)
		if err != nil {
			slog.WarnContext(ctx, "fluid surface: a guarded gesture's write failed; refused", "exposure_id", c.e.ID, "err", err)
			return workspacelink.Refusal(http.StatusServiceUnavailable, "unavailable", "the runtime could not keep this gesture; try again"), true
		}
		if ok {
			c.reacted = reacted
			return workspacelink.Answer{}, false
		}
		c.claimed = false
	}
	return fluidStale(), true
}

// check holds the gesture to stored tree t: the node still one the person
// sees (else the same 409 stale as a node the tree lacks), unchanged since
// what the page drew when exclusive, free when a claim.
func (c *fluidCommit) check(t fluid.Tree) (workspacelink.Answer, bool) {
	if fluid.FindNode(fluid.VisibleTree(t, c.viewer), c.msg.Node) == nil {
		return fluidStale(), true
	}
	return fluidGuardPrecheck(t, c.msg, c.guards)
}

// answer adds what the commit did to the publish's answer: whether the
// reaction applied (as fluidReaction.answer) and whether the node is now
// the person's.
func (c *fluidCommit) answer(body []byte) []byte {
	if c.react {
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
