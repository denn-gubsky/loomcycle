package credential

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
)

type recordAheadKey struct{}

// WithRecordAhead returns ctx with record, which every change the engine makes
// to a credential under it is told of right before its store write: after the
// engine has decided to make the change, so a refused one is never told, and
// before anything is stored. An export of a crypto key is told too, before the
// key is handed out. An error from record stops the change and is
// returned by the operation.
//
// record is given the row as the change will leave it, or, for a delete and
// an OAuth connect or disconnect, the row it acts on. A write that loses a race
// decides again and tells it again, so it may be called more than once for one
// operation, and with something else; and the operation may then find nothing
// left to do (Meta.Unchanged). It runs under the engine's write lock:
// it must not call the engine.
//
// It is on the context because the decision is the engine's, under its own
// read and lock, while who changed what, and where that is written, is the
// caller's. A change with none (a snapshot restore, a reseal) is made as is.
func WithRecordAhead(ctx context.Context, record func(Meta) error) context.Context {
	return context.WithValue(ctx, recordAheadKey{}, record)
}

func recordAhead(ctx context.Context, m Meta) error {
	if record, ok := ctx.Value(recordAheadKey{}).(func(Meta) error); ok {
		return record(m)
	}
	return nil
}

// replaceRow writes row over prev, the row the caller read, and answers with
// what it wrote; ErrRowChanged when prev is no longer what is stored.
func (e *Engine) replaceRow(ctx context.Context, row, prev credentialdef.Row) (Meta, error) {
	m := e.metaOfWritten(row)
	m.Replaced, m.ReplacedPlacement = true, prev.PlacedBy
	if len(row.LendTo) == 0 && len(prev.LendTo) > 0 {
		m.DroppedLend, m.DroppedLender = prev.LendTo, lenderOf(prev.Definition)
	}
	if err := recordAhead(ctx, m); err != nil {
		return Meta{}, err
	}
	wrote, ok, err := e.store.CredentialDefReplace(ctx, row, prev)
	if err != nil {
		return Meta{}, err
	}
	if !ok {
		return Meta{}, ErrRowChanged
	}
	m.Row = e.metaOfWritten(wrote).Row // with the times the store keeps
	return m, nil
}
