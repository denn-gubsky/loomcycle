package erasure_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
)

// The ontology release plane: its copies are redacted before the bindings that find
// them are cleared, and a failure on the way keeps the bindings (fail closed), so a
// re-run can still find the copies.

func hasError(errs []string, plane string) bool {
	for _, e := range errs {
		if strings.HasPrefix(e, plane+":") {
			return true
		}
	}
	return false
}

// TestService_BindingsStayWhenTheReleaseCopiesCannotBeRedacted: when the release
// redaction fails, or the bound subjects cannot be read for it, a live erasure clears
// no binding and reports the release plane as failed; when it succeeds, the bindings go
// after it.
func TestService_BindingsStayWhenTheReleaseCopiesCannotBeRedacted(t *testing.T) {
	ctx := context.Background()
	live := erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"}
	cases := []struct {
		name                       string
		boundErr, releaseErr       error
		wantCleared, wantRedaction bool
	}{
		{name: "redaction fails", releaseErr: errors.New("store fault"), wantRedaction: true},
		{name: "bound subjects unreadable", boundErr: errors.New("store fault")},
		{name: "redaction succeeds", wantCleared: true, wantRedaction: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSvc(t)
			f := &fakeSubjects{bound: boundPair()}
			wireSubjects(s, f)
			if tc.boundErr != nil {
				s.BoundSubjects = func(context.Context, string, string) ([]erasure.BoundSubject, error) {
					return nil, tc.boundErr
				}
			}
			var redacted bool
			var clearedFirst bool
			s.ReleaseCopies = func(_ context.Context, _ string, subjects []erasure.BoundSubject, dryRun bool) (erasure.ReleaseRedaction, error) {
				redacted, clearedFirst = !dryRun && len(subjects) == 2, f.cleared
				return erasure.ReleaseRedaction{Entries: 4, Releases: 2, Summaries: 1}, tc.releaseErr
			}
			res, err := s.Execute(ctx, live)
			if err != nil {
				t.Fatal(err)
			}
			if f.cleared != tc.wantCleared {
				t.Errorf("bindings cleared = %v, want %v", f.cleared, tc.wantCleared)
			}
			if redacted != tc.wantRedaction || clearedFirst {
				t.Errorf("redaction ran = %v (after clearing: %v), want %v before any clearing", redacted, clearedFirst, tc.wantRedaction)
			}
			if failed := hasError(res.Errors, "ontology_releases"); failed == tc.wantCleared {
				t.Errorf("errors = %v, want the release plane failed only when the bindings stay", res.Errors)
			}
			if tc.wantCleared && (res.Deleted["ontology_release_entries"] != 4 || res.Deleted["ontology_release_summaries"] != 1 ||
				res.Retained["ontology_releases"] == "" || strings.Contains(res.Retained["ontology_releases"][strings.Index(res.Retained["ontology_releases"], "Not rewritten"):], "summar")) {
				t.Errorf("deleted %v retained %q", res.Deleted, res.Retained["ontology_releases"])
			}
		})
	}
}

// TestService_DocumentReleaseRowsAreRedactedBeforeTheBindingsGo (RFC IB §3.6): the
// document release plane is counted in the report and the dry run, runs before the
// bindings are cleared with the subjects they name, and a failure keeps them (fail
// closed) and reports the plane.
func TestService_DocumentReleaseRowsAreRedactedBeforeTheBindingsGo(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name        string
		err         error
		wantCleared bool
	}{
		{name: "redaction fails", err: errors.New("store fault")},
		{name: "redaction succeeds", wantCleared: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSvc(t)
			f := &fakeSubjects{bound: boundPair()}
			wireSubjects(s, f)
			var calls []bool // dryRun per call
			var clearedFirst, wrongSubjects bool
			s.DocumentReleaseRows = func(_ context.Context, _ string, subjects []erasure.BoundSubject, dryRun bool) (erasure.DocumentReleaseRedaction, error) {
				calls = append(calls, dryRun)
				clearedFirst = clearedFirst || f.cleared
				wrongSubjects = wrongSubjects || len(subjects) != 2 || subjects[0].DocumentID != "d1"
				r := erasure.DocumentReleaseRedaction{Rows: 7, Releases: 2, Statements: 3}
				if dryRun {
					return r, nil
				}
				return r, tc.err
			}
			rep, err := s.Report(ctx, "acme", "alice")
			if err != nil {
				t.Fatal(err)
			}
			if got := rep.Tier2.Counts["document_release_rows"]; got != 7 {
				t.Errorf("report counts %d document release rows, want 7", got)
			}
			dry, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
			if err != nil {
				t.Fatal(err)
			}
			if dry.Deleted["document_release_rows"] != 7 || f.cleared {
				t.Errorf("dry run deleted %v (cleared %v), want 7 rows counted and nothing cleared", dry.Deleted, f.cleared)
			}
			res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
			if err != nil {
				t.Fatal(err)
			}
			if len(calls) != 3 || !calls[0] || !calls[1] || calls[2] || clearedFirst || wrongSubjects {
				t.Errorf("calls (dry runs) %v, cleared first %v, wrong subjects %v", calls, clearedFirst, wrongSubjects)
			}
			if f.cleared != tc.wantCleared {
				t.Errorf("bindings cleared = %v, want %v", f.cleared, tc.wantCleared)
			}
			if failed := hasError(res.Errors, "document_releases"); failed == tc.wantCleared {
				t.Errorf("errors = %v, want the document release plane failed only when the bindings stay", res.Errors)
			}
			if tc.wantCleared && (res.Deleted["document_release_rows"] != 7 || !strings.Contains(res.Retained["document_releases"], "7 recorded row(s)")) {
				t.Errorf("deleted %v retained %q", res.Deleted, res.Retained["document_releases"])
			}
		})
	}
}
