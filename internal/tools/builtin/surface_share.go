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
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fence"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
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
func (s *Surface) share(ctx context.Context, owner lifecycle.Owner, row store.WorkspaceRow, exp store.WorkspaceExposure, in surfaceInput) tools.Result {
	if r, ok := s.shareGate(ctx); !ok {
		return r
	}
	ms, err := decodeSurfaceMembers(in.Members)
	if err != nil {
		return workspaceRefusal("invalid_argument", err.Error())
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
		if o.Refused != "" {
			e["status"], e["error"] = "refused", o.Refused
		}
		res = append(res, e)
	}
	return workspaceOK(map[string]any{"workspace": row.Name, "exposure_id": exp.ID, "members": res,
		"note": "each member opens the page with their own sign-in; their gestures reach you as theirs, and what the page shows may reach every member"})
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
// as untrusted: another person's input. A member reached through a group
// is listed by the group; their own state is the page's alone until P3's
// presence names them.
func (s *Surface) withMembers(ctx context.Context, row store.WorkspaceRow, exp store.WorkspaceExposure, res tools.Result) tools.Result {
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		return workspaceRefusal("internal", "the state could not be read back")
	}
	ms, err := s.Workspace.Manager.SurfaceMembers(ctx, row.TenantID, exp.ID)
	if err != nil && !errors.Is(err, lifecycle.ErrExposureNotFound) {
		return workspaceError(err, row.Name)
	}
	list := make([]map[string]any, 0, len(ms))
	for _, m := range ms {
		e := map[string]any{"kind": m.Kind, "id": m.MemberID, "role": m.Role}
		if m.ExpiresAt != nil {
			e["expires_at"] = m.ExpiresAt.UTC().Format(time.RFC3339)
		}
		if m.Kind == store.WorkspaceMemberUser {
			msgs, err := s.Store.ChannelPeek(ctx, row.TenantID, wsspec.StoredName(row.ID, wsspec.MemberStateChannel(exp.ID, m.MemberID)), store.MemoryScopeTenant, "", "", 1)
			if err == nil && len(msgs) > 0 && msgs[len(msgs)-1].PublishedByUserID == wsspec.PersonPublisher(m.MemberID) {
				var st fluid.State
				if json.Unmarshal(msgs[len(msgs)-1].Payload, &st) == nil {
					e["shown_rev"] = st.Rev
					e["state"] = fencedMemberState(st)
				}
			}
		}
		list = append(list, e)
	}
	out["members"] = list
	return workspaceOK(out)
}

func fencedMemberState(st fluid.State) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{"local": st.Local, "host": st.Host})
	body := fence.EscapeUntrusted(strings.TrimSuffix(b.String(), "\n"))
	return fmt.Sprintf("<%s>\n%s\n</%s>", surfaceDataKind, body, surfaceDataKind)
}
