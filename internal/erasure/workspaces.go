package erasure

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Durable workspaces (RFC GW P12, ruling Q2): kept past their run under the
// user, they go only on discard or the user's erasure. The rows are this
// layer's to count; removing them is the workspace layer's
// (EraseDurableWorkspaces), since the worker removes each directory.

const durablePlane = "workspaces_durable"

// eraseDurableWorkspaces counts the subject's durable workspaces on a dry
// run, and otherwise has the workspace layer remove them. Execute's step.
func (s *Service) eraseDurableWorkspaces(ctx context.Context, tenant, subject string, dryRun bool, res *Result, fail func(string, error)) {
	n, err := s.Store.WorkspaceCountDurableByUser(ctx, tenant, subject)
	if err != nil {
		fail(durablePlane, err)
		return
	}
	if n == 0 {
		return
	}
	if dryRun {
		res.Deleted[durablePlane] = n
		return
	}
	if s.EraseDurableWorkspaces == nil {
		res.Retained[durablePlane] = fmt.Sprintf("%d durable workspace(s) of this subject are kept: this transport has no workspace layer to remove them; discard them, or erase again where workspaces are served", n)
		return
	}
	removed, err := s.EraseDurableWorkspaces(ctx, tenant, subject)
	if err != nil {
		fail(durablePlane, err)
	}
	res.Deleted[durablePlane] = removed
	// Deleted holds only what is gone. What is left is being removed, by a
	// worker that is away or one that failed: named, so the response does
	// not read as a finished erasure.
	left, err := s.Store.WorkspaceCountDurableByUser(ctx, tenant, subject)
	if err != nil {
		fail(durablePlane, err)
		return
	}
	if left > 0 {
		res.Retained[durablePlane] = fmt.Sprintf("%d durable workspace(s) of this subject are not removed yet: their files stay until their worker removes them, at its next attach when it is away; count them again with a report", left)
	}
}

// A person's traces on other people's shared surfaces (RFC IH): the rows
// saying when their pages were open (presence), and the member entries
// naming them. Both are the subject's own data, gone with the erasure. A
// removed entry ends a member's live page at its next recheck: admission
// reads the entries fresh on every request.
const (
	surfacePresencePlane = "workspace_surface_presence"
	surfaceMembersPlane  = "workspace_surface_members"
	// surfaceMediaPlane is the pictures the subject's surfaces pinned (RFC
	// IR §4.2). They are stored once per tenant by content, not by who
	// pinned them, so what goes is what no other user's surface shows.
	surfaceMediaPlane = "workspace_surface_media"
)

const retainedSurfaceMedia = "a picture the subject's surfaces showed that another user's surface " +
	"in the tenant still shows is kept: surface media are stored once per tenant by their content, " +
	"so the same bytes pinned by two people are one file, and it goes when the last surface showing it does."

// surfaceMemberships is the subject's own member entries (kind user) on
// the tenant's live surfaces.
func (s *Service) surfaceMemberships(ctx context.Context, tenant, subject string) ([]store.WorkspaceExposureMember, error) {
	all, err := s.Store.WorkspaceExposureMembershipsOf(ctx, tenant, subject, nil)
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, m := range all {
		if m.TenantID == tenant && m.Kind == store.WorkspaceMemberUser && m.MemberID == subject {
			out = append(out, m)
		}
	}
	return out, nil
}

// countSurfaceTraces is the report's count of both planes.
func (s *Service) countSurfaceTraces(ctx context.Context, tenant, subject string, set func(string, int64), fail func(string, error)) {
	if n, err := s.Store.WorkspaceExposurePresenceCountSubject(ctx, tenant, subject); err != nil {
		fail(surfacePresencePlane, err)
	} else {
		set(surfacePresencePlane, int64(n))
	}
	if ms, err := s.surfaceMemberships(ctx, tenant, subject); err != nil {
		fail(surfaceMembersPlane, err)
	} else {
		set(surfaceMembersPlane, int64(len(ms)))
	}
	if only, _, err := s.Store.SurfaceMediaOfSubject(ctx, tenant, subject); err != nil {
		fail(surfaceMediaPlane, err)
	} else {
		set(surfaceMediaPlane, int64(len(only)))
	}
}

// subjectMedia is what the subject's surfaces show, read before their
// surfaces close (which drops the refs that say so). ok is false when it
// could not be read; the fault is recorded once.
type subjectMedia struct {
	only, shared []string
	ok           bool
}

func (s *Service) readSubjectMedia(ctx context.Context, tenant, subject string, fail func(string, error)) subjectMedia {
	only, shared, err := s.Store.SurfaceMediaOfSubject(ctx, tenant, subject)
	if err != nil {
		fail(surfaceMediaPlane, err)
		return subjectMedia{}
	}
	return subjectMedia{only: only, shared: shared, ok: true}
}

// What still names the subject on other people's surfaces after an erasure:
// the owners' content and the audit trail, which an erasure does not edit.
// Named in Retained so the response stays the whole record.
const (
	retainedSurfaceClaims = "a surface's stored tree may still name the subject in a claim " +
		"(claimed_by _person:<subject>): the tree is its owner's, written by their agent; the claim " +
		"goes when it is released or the agent sends a new tree."
	retainedSurfaceMessages = "the subject's events and the runtime's presence notices about them " +
		"(_person:<subject>, member) stay on the surface owners' workspace channels: the channels are " +
		"the owners', and their messages go only by the channel's own bounds (max_messages, ttl)."
	retainedSurfaceMemberAudit = "the surface_member_added and surface_member_removed audit records " +
		"naming the subject stay in the audit trail (see audit_chain)."
)

// eraseSurfaceTraces counts both planes on a dry run, and otherwise removes
// them. Execute's step. The member entries go before the presence rows: a
// presence write needs the subject's entry (or ownership) in the same
// statement, so a page of theirs that ends between the two steps writes
// nothing the second step would miss.
func (s *Service) eraseSurfaceTraces(ctx context.Context, tenant, subject string, media subjectMedia, dryRun bool, res *Result, fail func(string, error)) {
	res.Retained["workspace_surface_claims"] = retainedSurfaceClaims
	res.Retained["workspace_surface_messages"] = retainedSurfaceMessages
	res.Retained["workspace_surface_member_audit"] = retainedSurfaceMemberAudit
	if len(media.shared) > 0 {
		res.Retained[surfaceMediaPlane] = retainedSurfaceMedia
	}
	if dryRun {
		s.countSurfaceTraces(ctx, tenant, subject, func(p string, n int64) { res.Deleted[p] = int(n) }, fail)
		return
	}
	if ms, err := s.surfaceMemberships(ctx, tenant, subject); err != nil {
		fail(surfaceMembersPlane, err)
	} else {
		key := []store.WorkspaceExposureMemberKey{{Kind: store.WorkspaceMemberUser, MemberID: subject}}
		for _, m := range ms {
			removed, err := s.Store.WorkspaceExposureMemberDelete(ctx, tenant, m.ExposureID, key)
			if err != nil {
				fail(surfaceMembersPlane, err)
				continue
			}
			res.Deleted[surfaceMembersPlane] += len(removed)
		}
	}
	if n, err := s.Store.WorkspaceExposurePresenceDeleteSubject(ctx, tenant, subject); err != nil {
		fail(surfacePresencePlane, err)
	} else {
		res.Deleted[surfacePresencePlane] = n
	}
	// The subject's pages are closed by now (endAccount) and their durable
	// workspaces deleted (eraseDurableWorkspaces), so the refs that named
	// the pictures only they showed are gone: those go now, not a grace
	// later. Only those: another user's picture in its grace is not the
	// subject's, and one a surface still refers to is kept.
	if !media.ok {
		return
	}
	n, _, err := s.Store.SurfaceMediaRelease(ctx, tenant, media.only)
	if err != nil {
		// Their refs are gone, so a second erasure does not find them.
		fail(surfaceMediaPlane, fmt.Errorf("%w (what is left is unreferenced and goes with the sweep, a day after it was pinned)", err))
	}
	if err == nil || n > 0 { // some may have gone before one failed
		res.Deleted[surfaceMediaPlane] = n
	}
}
