package builtin

// surface_share.go — Surface op=share and op=unshare, and op=state's
// with_members (RFC IH P1, §6.2, §6.5): the owning agent lets other people
// of its user's tenant into the surface it opened, as viewers or
// participants, and takes them out again.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fence"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// surfaceMemberInput is one entry of op=share's and op=unshare's members.
type surfaceMemberInput struct {
	Kind      string     `json:"kind"`
	ID        string     `json:"id"`
	Role      string     `json:"role"`
	ExpiresAt *time.Time `json:"expires_at"`
}

func decodeSurfaceMembers(raw json.RawMessage) ([]surfaceMemberInput, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out []surfaceMemberInput
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("members: a list of {kind: user|group, id, role: viewer|participant, expires_at?}: %v", err)
	}
	return out, nil
}

// shareGate refuses a share op the run may not make: the grant
// (workspace.surface_share, held only when the parent run held it too) and
// the operator's switch.
func (s *Surface) shareGate(ctx context.Context) (tools.Result, bool) {
	if !tools.PolicyOf(ctx).Workspace.SurfaceShare {
		return workspaceRefusal("not_granted", "this agent's workspace grant does not allow sharing surfaces (workspace.surface_share)"), false
	}
	if !s.Workspace.Manager.SharingLimits().Enabled {
		return workspaceRefusal("sharing_off", lifecycle.ErrSharingOff.Error()), false
	}
	return tools.Result{}, true
}

// share adds members to the surface the run's workspace shows. The tenant
// is the run's, never the input's: an entry names an id only.
func (s *Surface) share(ctx context.Context, owner lifecycle.Owner, pol tools.WorkspacePolicyValue, row store.WorkspaceRow, exp store.WorkspaceExposure, in surfaceInput) tools.Result {
	if r, ok := s.shareGate(ctx); !ok {
		return r
	}
	ms, err := decodeSurfaceMembers(in.Members)
	if err != nil {
		return workspaceRefusal("invalid_argument", err.Error())
	}
	if len(ms) == 0 && in.PresenceEvents != nil {
		// Only the presence notices change (RFC IH §6.8).
		if r, ok := s.setPresenceEvents(ctx, row, exp, *in.PresenceEvents); !ok {
			return r
		}
		return workspaceOK(map[string]any{"workspace": row.Name, "exposure_id": exp.ID, "presence_events": *in.PresenceEvents})
	}
	if len(ms) == 0 {
		return workspaceRefusal("invalid_argument", "share needs members")
	}
	entries := make([]lifecycle.MemberEntry, 0, len(ms))
	for _, m := range ms {
		entries = append(entries, lifecycle.MemberEntry{Kind: m.Kind, ID: m.ID, Role: m.Role, ExpiresAt: m.ExpiresAt})
	}
	out, err := s.Workspace.Manager.ShareSurface(ctx, owner.TenantID, exp.ID,
		lifecycle.MemberGrantor{Kind: "run", ID: owner.RunID, Subject: owner.UserID}, entries, false, in.WithFeeds)
	if err != nil {
		return shareRefusal(err, row.Name)
	}
	res := make([]map[string]any, 0, len(out))
	for _, o := range out {
		e := map[string]any{"kind": o.Kind, "id": o.ID, "role": o.Role, "status": "added"}
		if o.RunID != "" && o.RunID != o.ID {
			e["run_id"] = o.RunID
		}
		if o.Kind == store.WorkspaceMemberRun && o.Refused == "" && !pol.SurfaceJoin {
			// A sub-agent holds surface_join only when its parent does: a
			// child of this run cannot act yet. A run of another tree may.
			e["note"] = "added, but this agent does not hold workspace.surface_join, so its own sub-agents cannot act on the surface; a run must hold surface_join to act"
		}
		if o.Refused != "" {
			e["status"], e["error"] = "refused", o.Refused
		}
		res = append(res, e)
	}
	answer := map[string]any{"workspace": row.Name, "exposure_id": exp.ID, "members": res,
		"note": "each member opens the page with their own sign-in; their gestures reach you as theirs, and what the page shows may reach every member"}
	if pol.App != nil && !pol.App.AppShared {
		// RFC IO Q8: the programs in this workspace act with this run's
		// authority, so while others share the surface they are refused.
		answer["app_note"] = "while the surface is shared, programs in this workspace are refused their calls to loomcycle (app_surface_shared): your app grant does not set workspace.app.app_shared"
	}
	if in.PresenceEvents != nil {
		if r, ok := s.setPresenceEvents(ctx, row, exp, *in.PresenceEvents); !ok {
			return r
		}
		answer["presence_events"] = *in.PresenceEvents
	}
	return workspaceOK(answer)
}

// setPresenceEvents sets whether the surface tells the run, on input, when
// a member comes or goes (RFC IH §6.8).
func (s *Surface) setPresenceEvents(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, on bool) (tools.Result, bool) {
	if err := s.Workspace.Manager.SetSurfacePresenceEvents(ctx, row.TenantID, exp.ID, on); err != nil {
		return shareRefusal(err, row.Name), false
	}
	return tools.Result{}, true
}

// unshare removes the named members, or every one with all.
func (s *Surface) unshare(ctx context.Context, owner lifecycle.Owner, row store.WorkspaceRow, exp store.WorkspaceExposure, in surfaceInput) tools.Result {
	if !tools.PolicyOf(ctx).Workspace.SurfaceShare {
		return workspaceRefusal("not_granted", "this agent's workspace grant does not allow sharing surfaces (workspace.surface_share)")
	}
	ms, err := decodeSurfaceMembers(in.Members)
	if err != nil {
		return workspaceRefusal("invalid_argument", err.Error())
	}
	if in.All == (len(ms) > 0) {
		return workspaceRefusal("invalid_argument", "unshare takes members, or all: true, not both")
	}
	var keys []store.WorkspaceExposureMemberKey
	for _, m := range ms {
		keys = append(keys, store.WorkspaceExposureMemberKey{Kind: m.Kind, MemberID: m.ID})
	}
	gone, err := s.Workspace.Manager.UnshareSurface(ctx, owner.TenantID, exp.ID,
		lifecycle.MemberGrantor{Kind: "run", ID: owner.RunID, Subject: owner.UserID}, keys)
	if err != nil {
		return shareRefusal(err, row.Name)
	}
	removed := make([]map[string]any, 0, len(gone))
	for _, g := range gone {
		removed = append(removed, map[string]any{"kind": g.Kind, "id": g.MemberID, "role": g.Role})
	}
	return workspaceOK(map[string]any{"workspace": row.Name, "exposure_id": exp.ID, "removed": removed})
}

func shareRefusal(err error, name string) tools.Result {
	switch {
	case errors.Is(err, lifecycle.ErrSharingOff):
		return workspaceRefusal("sharing_off", err.Error())
	case errors.Is(err, lifecycle.ErrFeedsShared):
		return workspaceRefusal("feeds_shared", err.Error()+": members would see what the feeds fetch with your user's credentials; pass with_feeds: true to share it anyway, where the operator allows it (workspace.surface.sharing.allow_with_feeds)")
	case errors.Is(err, lifecycle.ErrMemberLimit):
		return workspaceRefusal("limit", err.Error())
	case errors.Is(err, lifecycle.ErrShareArgument):
		return workspaceRefusal("invalid_argument", err.Error())
	case errors.Is(err, lifecycle.ErrExposureNotFound):
		return workspaceRefusal("not_found", fmt.Sprintf("workspace %q shows no surface: open one first", name))
	}
	return workspaceError(err, name)
}

// withMembers adds op=state's with_members (RFC IH §6.5): the surface's
// entries, and each user entry's own bound input and host context, fenced
// as untrusted: another person's input; and (RFC IH §6.8) who has the page
// open, by subject, a group's people included, each with their own state.
func (s *Surface) withMembers(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, res tools.Result) tools.Result {
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		return workspaceRefusal("internal", "the state could not be read back")
	}
	ms, err := s.Workspace.Manager.SurfaceMembers(ctx, row.TenantID, exp.ID)
	if err != nil && !errors.Is(err, lifecycle.ErrExposureNotFound) {
		return workspaceError(err, row.Name)
	}
	// Who has the page open (RFC IH §6.8): the core's records, read from
	// the store, so every replica's pages count. A fault leaves presence
	// out of the answer, never the members.
	now := time.Now()
	seen, perr := workspacelink.ReadPresence(ctx, s.Store, row.TenantID, exp.ID, now)
	list := make([]map[string]any, 0, len(ms))
	for _, m := range ms {
		e := map[string]any{"kind": m.Kind, "id": m.MemberID, "role": m.Role}
		if m.ExpiresAt != nil {
			e["expires_at"] = m.ExpiresAt.UTC().Format(time.RFC3339)
		}
		if m.Kind == store.WorkspaceMemberUser {
			s.addMemberState(ctx, row, exp, m.MemberID, e)
			if p, ok := seen[m.MemberID]; ok {
				e["present"], e["last_seen"] = p.Present(now), p.At.UTC().Format(time.RFC3339)
			}
		}
		list = append(list, e)
	}
	out["members"] = list
	if perr == nil {
		out["people"] = s.presentPeople(ctx, row, exp, seen, now)
	}
	return workspaceOK(out)
}

// addMemberState adds member subject's own bound input and device to e,
// fenced as untrusted, when the core keeps any.
func (s *Surface) addMemberState(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, subject string, e map[string]any) {
	msgs, err := s.Store.ChannelPeek(ctx, row.TenantID, wsspec.StoredName(row.ID, wsspec.MemberStateChannel(exp.ID, subject)), store.MemoryScopeTenant, "", "", 1)
	if err != nil || len(msgs) == 0 || msgs[len(msgs)-1].PublishedByUserID != wsspec.PersonPublisher(subject) {
		return
	}
	var st fluid.State
	if json.Unmarshal(msgs[len(msgs)-1].Payload, &st) == nil {
		e["shown_rev"] = st.Rev
		e["state"] = fencedMemberState(st)
	}
}

// presentPeople is everyone the presence records name, by subject: the
// owner and each member, a group's people included, with the role they
// held when last seen, whether they are present now, and a member's own
// input and device (the owner's is op=state's own local and host).
func (s *Surface) presentPeople(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, seen map[string]workspacelink.Presence, now time.Time) []map[string]any {
	subjects := make([]string, 0, len(seen))
	for subj := range seen {
		subjects = append(subjects, subj)
	}
	slices.Sort(subjects)
	people := make([]map[string]any, 0, len(subjects))
	for _, subj := range subjects {
		p := seen[subj]
		e := map[string]any{"subject": subj, "role": p.Role, "present": p.Present(now), "last_seen": p.At.UTC().Format(time.RFC3339)}
		if subj != exp.UserID {
			s.addMemberState(ctx, row, exp, subj, e)
		}
		people = append(people, e)
	}
	return people
}

func fencedMemberState(st fluid.State) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{"local": st.Local, "host": st.Host})
	body := fence.EscapeUntrusted(strings.TrimSuffix(b.String(), "\n"))
	return fmt.Sprintf("<%s>\n%s\n</%s>", surfaceDataKind, body, surfaceDataKind)
}
