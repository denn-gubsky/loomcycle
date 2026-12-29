package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// hookRootMetadata is a run's trusted metadata for the hooks of its tree
// (hooks.RootMetadata), read from the root run's record: the record outlives a
// restart, so a resumed run's hooks see what they saw before. It is masked and
// capped there (runMetadataRecord), and a no-trace run's holds none.
//
// The root must be in the run's own tenant: metadata is one tenant's, and a
// sub-run always shares its root's.
func (s *Server) hookRootMetadata(ctx context.Context, rootRunID string) (map[string]json.RawMessage, error) {
	if s.store == nil {
		return nil, errors.New("no store: a run's metadata is not kept")
	}
	run, err := s.store.GetRun(ctx, rootRunID)
	if err != nil {
		return nil, fmt.Errorf("read root run %s: %w", rootRunID, err)
	}
	if run.TenantID != tools.RunIdentity(ctx).TenantID {
		return nil, fmt.Errorf("root run %s is in another tenant", rootRunID)
	}
	if len(run.RunConfig) == 0 {
		return nil, nil
	}
	rec, ok := decodeRunConfig(run.RunConfig)
	if !ok {
		return nil, fmt.Errorf("root run %s: its record does not decode", rootRunID)
	}
	if len(rec.Metadata) == 0 {
		return nil, nil
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(rec.Metadata, &meta); err != nil {
		return nil, fmt.Errorf("root run %s: metadata: %w", rootRunID, err)
	}
	return meta, nil
}

// storedRunHookIdentity is a run as its hooks see it, built from its row: for
// hooks fired outside its loop (a manual compaction), where no ctx carries it.
func (s *Server) storedRunHookIdentity(ctx context.Context, run store.Run) hooks.Identity {
	ident := hooks.Identity{Agent: run.Agent, UserID: run.UserID, AgentID: run.AgentID, Tenant: run.TenantID, RunID: run.ID}
	if s.hookDispatcher != nil {
		ident.RootRunID = store.ServedRootRunID(ctx, s.store.GetRun, run)
	}
	return ident
}
