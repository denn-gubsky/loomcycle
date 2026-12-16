package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// templateDeletingStore deletes the template's author right after its row
// is written, as a delete racing the save (while its archive was packed)
// would.
type templateDeletingStore struct {
	Store
	users store.Store
}

func (s templateDeletingStore) WorkspaceTemplateCreate(ctx context.Context, row store.WorkspaceTemplateRow) (store.WorkspaceTemplateRow, error) {
	out, err := s.Store.WorkspaceTemplateCreate(ctx, row)
	if err == nil {
		_, err = s.users.UserDelete(ctx, row.TenantID, row.AuthorUser)
	}
	return out, err
}

// A user deleted while their template was packed keeps no template: the
// save checks the owner's gate again once the row is written, and removes
// it.
func TestOwnerAlive_SaveTemplateRacingTheDeleteKeepsNothing(t *testing.T) {
	f := newTemplateFixture(t, Limits{MaxPerRun: 4})
	ctx := context.Background()
	if err := f.st.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "tenant", Status: "active", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	f.m.store = templateDeletingStore{Store: f.st, users: f.st}
	if _, err := f.m.SaveTemplate(ctx, f.alice, f.src, f.ck, "env", store.WorkspaceTemplateUser); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("a save raced by its author's delete = %v; want ErrOwnerGone", err)
	}
	if n, err := f.st.WorkspaceTemplateCount(ctx, "acme"); err != nil || n != 0 {
		t.Fatalf("templates after the raced save = %d, %v; want none", n, err)
	}
}
