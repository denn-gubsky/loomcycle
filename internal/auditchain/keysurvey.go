package auditchain

import (
	"context"
	"errors"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// KeySurvey counts the chain signatures (rows, heads and retention anchors)
// by the key they verify under (RFC JE). It answers "what still needs the
// previous key", not "is the chain intact": that is Verify.
type KeySurvey struct {
	Current  int64
	Previous int64
	// Unknown signatures verify under neither key.
	Unknown int64
	// Overlap counts the rows signed with the previous key after a row signed
	// with the current one, which Verify and the prune refuse. Replicas
	// restarted one by one for a key change leave them. Always 0 from
	// SampleKeys, which cannot see one.
	Overlap int64
	// OverlapChains is how many chains have such rows.
	OverlapChains int
}

func (s *KeySurvey) add(by signedBy) {
	switch by {
	case signedByCurrent:
		s.Current++
	case signedByPrevious:
		s.Previous++
	default:
		s.Unknown++
	}
}

// KeySurveyStore is what a survey reads through.
type KeySurveyStore interface {
	ChainReader
	AuditTenants(ctx context.Context) ([]string, error)
}

// SurveyKeys checks every signature of every chain. It reads the whole
// stream, as verification does.
func SurveyKeys(ctx context.Context, st KeySurveyStore, keys ChainKeys) (KeySurvey, error) {
	return keys.survey(ctx, st, func(s *KeySurvey, head store.AuditHead) error {
		// The rotation point a prune carried in the anchor counts, as it does
		// in Verify: rows after it may no longer be signed with the old key.
		st0, _ := keys.checkAnchor(head)
		rotated, overlap := st0.Rotated, int64(0)
		for after := int64(0); ; {
			rows, err := st.AuditEventsList(ctx, head.TenantID, after, verifyPage)
			if err != nil {
				return err
			}
			for _, r := range rows {
				by := keys.which(r.MAC, macRow, head.TenantID, r.Seq, r.Hash)
				s.add(by)
				switch {
				case by == signedByCurrent:
					rotated = true
				case by == signedByPrevious && rotated:
					overlap++
				}
				after = r.Seq
			}
			if len(rows) < verifyPage {
				break
			}
		}
		if overlap > 0 {
			s.Overlap += overlap
			s.OverlapChains++
		}
		return nil
	})
}

// SampleKeys checks at most three signatures per chain: the head, the
// retention anchor and the oldest kept row. Old signatures sit there unless
// replicas overlapped during the key change, which only SurveyKeys sees.
func SampleKeys(ctx context.Context, st KeySurveyStore, keys ChainKeys) (KeySurvey, error) {
	return keys.survey(ctx, st, func(s *KeySurvey, head store.AuditHead) error {
		rows, err := st.AuditEventsList(ctx, head.TenantID, 0, 1)
		if err != nil {
			return err
		}
		for _, r := range rows {
			s.add(keys.which(r.MAC, macRow, head.TenantID, r.Seq, r.Hash))
		}
		return nil
	})
}

func (k ChainKeys) survey(ctx context.Context, st KeySurveyStore, rows func(*KeySurvey, store.AuditHead) error) (KeySurvey, error) {
	var s KeySurvey
	tenants, err := st.AuditTenants(ctx)
	if err != nil {
		return s, err
	}
	for _, t := range tenants {
		head, err := st.AuditHeadGet(ctx, t)
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			continue
		}
		if err != nil {
			return s, err
		}
		head.TenantID = t
		s.add(k.which(head.MAC, macHead, t, head.Seq, head.Hash))
		if head.AnchorSeq > 0 {
			s.add(k.which(head.AnchorMAC, macAnchor, t, head.AnchorSeq, head.AnchorHash, head.AnchorState))
		}
		if err := rows(&s, head); err != nil {
			return s, err
		}
	}
	return s, nil
}
