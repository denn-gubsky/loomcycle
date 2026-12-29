package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/storetest"
)

func TestVolumeCreatorContract(t *testing.T) {
	storetest.RunVolumeCreator(t, func(t *testing.T) (store.Store, func()) {
		s := newTestStore(t)
		return s, func() { _ = s.Close() }
	})
}

// A volume whose recorded creator cannot be read is a corrupt row, which no
// retry repairs: resolved for a run it is refused as one, not as a read worth
// trying again. The caller's text names the volume and not what is stored.
func TestVolumeDef_UnreadableCreatorIsACorruptRow(t *testing.T) {
	ctx := context.Background()
	for name, set := range map[string]string{
		"unknown class":      `creator_subject = '', creator_class = 'martian'`,
		"unreadable subject": `creator_subject = '{', creator_class = 'member'`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			defer s.Close()
			if _, err := s.db.ExecContext(ctx, `INSERT INTO volume_defs(tenant_id, name, definition, created_at, updated_at) VALUES ('acme', 'work', '{"path":"/x","mode":"rw"}', 1, 1)`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.ExecContext(ctx, `UPDATE volume_defs SET `+set); err != nil {
				t.Fatal(err)
			}
			_, ok, err := lookup.VolumeDef(ctx, nil, s, "acme", "work")
			if ok || err == nil || errors.Is(err, store.ErrVolumeUnavailable) || !strings.HasPrefix(err.Error(), "volume_corrupt: ") {
				t.Fatalf("ok=%v err=%v, want volume_corrupt", ok, err)
			}
			if strings.Contains(err.Error(), "martian") || strings.Contains(err.Error(), "creator") {
				t.Errorf("the stored value reaches the caller: %v", err)
			}
		})
	}
}

// The guide's repair of an unreadable creator: with both columns cleared the
// volume resolves again, as one whose creator was not recorded.
func TestVolumeDef_AClearedCreatorMakesTheRowUsableAgain(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	defer s.Close()
	for _, q := range []string{
		`INSERT INTO volume_defs(tenant_id, name, definition, created_at, updated_at, creator_subject, creator_class) VALUES ('acme', 'work', '{"path":"/x","mode":"rw"}', 1, 1, '', 'martian')`,
		`UPDATE volume_defs SET creator_subject = NULL, creator_class = NULL WHERE tenant_id = 'acme' AND name = 'work'`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if row, err := s.VolumeDefGetByName(ctx, "acme", "work"); err != nil || row.Creator != (store.DefPromoter{}) {
		t.Errorf("row %+v, %v; want it with no recorded creator", row, err)
	}
}

// A deleted volume's recorded creator that cannot be read is damage too: no
// retry of the create clears it.
func TestVolumeDefLeftoverCreator_UnreadableIsACorruptRow(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	defer s.Close()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO volume_def_leftovers(tenant_id, name, creator_subject, creator_class) VALUES ('acme', 'work', '', 'martian')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.VolumeDefLeftoverCreator(ctx, "acme", "work"); !errors.Is(err, store.ErrVolumeCorrupt) {
		t.Errorf("err = %v, want volume_corrupt", err)
	}
}
