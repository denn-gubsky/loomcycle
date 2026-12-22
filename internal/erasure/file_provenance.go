package erasure

import "context"

// File provenance (RFC HE F4, RFC HS S1) names a person up to three times: who
// uploaded a file (uploaded_by), whose run wrote it into a volume (written_by)
// and who asked for a generated one (RFC IT), whose prompt goes with the name.
// The files are volume files, not the subject's to lose with the subject, so the
// rows stay and the subject's name is cleared from them: a file with no
// writer on record is then an operator's only (RFC HS D6).

const fileProvenancePlane = "file_provenance_names"

// eraseFileProvenance counts the tenant's rows naming the subject on a dry
// run, and otherwise clears the name from them. Execute's step.
func (s *Service) eraseFileProvenance(ctx context.Context, tenant, subject string, dryRun bool, res *Result, fail func(string, error)) {
	if dryRun {
		n, err := s.Store.FileProvenanceCountSubject(ctx, tenant, subject)
		if err != nil {
			fail(fileProvenancePlane, err)
			return
		}
		res.Deleted[fileProvenancePlane] = n
		return
	}
	n, err := s.Store.FileProvenanceClearSubject(ctx, tenant, subject)
	if err != nil {
		fail(fileProvenancePlane, err)
	}
	res.Deleted[fileProvenancePlane] = n
}
