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
