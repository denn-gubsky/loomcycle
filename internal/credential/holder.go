package credential

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
)

// Writer names the member who wrote an agent-scope credential, or set its
// lend_to, as the agent's holder. One with no Subject is a member an erasure
// removed the name of: it holds nothing, so what it wrote stays refused.
type Writer struct {
	TenantID string `json:"tenant_id"`
	Subject  string `json:"subject"`
}

// HoldsAgent reports whether w still holds agent in tenantID.
type HoldsAgent func(ctx context.Context, tenantID, agent string, w Writer) (bool, error)

// SetHoldsAgent sets the check of a member-written agent credential. Called
// once at boot, before any run. Without it such a credential is refused.
func (e *Engine) SetHoldsAgent(f HoldsAgent) { e.holdsAgent = f }

// ErrFormerHolder is returned when the credential a name resolves to was
// written by a member as the agent's holder, and that member no longer holds
// the agent. Its authority was the hold: were it still used, a former holder's
// value would go out in everyone's runs of an agent an operator or a colleague
// has since taken over. It is held, not missing (HeldButUnusable): nothing
// stands in for it, so its going away is seen and not silent.
var ErrFormerHolder = errors.New("credential: this credential was written by a former holder of the agent")

// ErrHolderUnknown is returned when a member wrote the credential as the
// agent's holder and who holds the agent now could not be read; it wraps the
// cause. The credential is not used, and neither is another in its place
// (HeldButUnusable), but unlike ErrFormerHolder it says nothing about the
// writer: the next try may find they still hold the agent.
var ErrHolderUnknown = errors.New("credential: who holds the agent could not be read, so a credential a member stored for it was not used")

// usableErr is why row, found for name, may not be used by anyone: it has
// expired, or whoever wrote it lost the authority they wrote it with.
func (e *Engine) usableErr(ctx context.Context, row credentialdef.Row, name string) error {
	if err := e.expiredErr(row, name); err != nil {
		return err
	}
	return e.holderErr(ctx, row)
}

// holderErr refuses a member-written agent credential whose writer does not
// hold the agent now, and one whose holder could not be read.
func (e *Engine) holderErr(ctx context.Context, row credentialdef.Row) error {
	former, err := e.formerHolder(ctx, row)
	switch {
	case err != nil:
		return err
	case former:
		return fmt.Errorf("%w (%q of agent %q); the agent's holder stores it again in a run, or an operator deletes it (scope_id, outside a run) or stores it again in a run", ErrFormerHolder, row.Name, row.ScopeID)
	}
	return nil
}

// formerHolder reports whether row was written by a member as the agent's
// holder who no longer is; ErrHolderUnknown when that could not be read. Only a
// row that names such a writer costs the check's store read.
//
// A row that names none is not checked, and that means "unknown", not "an
// operator's": everything stored before the writer was recorded, values
// written by an operator's run or under a rule, and every crypto key. A key is
// left out on purpose, since refusing it would lock the data it protects;
// covering one would need a writer per version, as a member may add a version
// to an operator's key.
func (e *Engine) formerHolder(ctx context.Context, row credentialdef.Row) (bool, error) {
	if row.Scope != "agent" {
		return false, nil
	}
	return e.noLongerHolds(ctx, row, writerOf(row.Definition))
}

// noLongerHolds reports whether w, a member who acted on row as the holder of
// its agent, holds it no more; false for nil. ErrHolderUnknown when that could
// not be read.
func (e *Engine) noLongerHolds(ctx context.Context, row credentialdef.Row, w *Writer) (bool, error) {
	if w == nil {
		return false, nil
	}
	if e.holdsAgent == nil {
		return false, fmt.Errorf("%w (%q of agent %q): nothing here can say who holds it", ErrHolderUnknown, row.Name, row.ScopeID)
	}
	holds, err := e.holdsAgent(ctx, row.TenantID, row.ScopeID, *w)
	if err != nil {
		return false, fmt.Errorf("%w (%q of agent %q): %w", ErrHolderUnknown, row.Name, row.ScopeID, err)
	}
	return !holds, nil
}

// markHolder sets on m, read from row, whether a former holder wrote it. A
// holder that cannot be read is not reported as a former one: it is logged, and
// left in HolderErr for a caller whose answer depends on it.
func (e *Engine) markHolder(ctx context.Context, m *Meta, row credentialdef.Row) {
	m.FormerHolder, m.HolderErr = e.formerHolder(ctx, row)
	lendErr := m.HolderErr
	if w, l := writerOf(row.Definition), lenderOf(row.Definition); w != nil && l != nil && *w == *l {
		m.LendFormerHolder = m.FormerHolder // one member, one read
	} else {
		m.LendFormerHolder, lendErr = e.noLongerHolds(ctx, row, l)
	}
	if err := errors.Join(m.HolderErr, lendErr); err != nil {
		slog.WarnContext(ctx, "credential: who holds the agent could not be read", "tenant", row.TenantID, "agent", row.ScopeID, "credential", row.Name, "err", err)
	}
}

// writerOf reads the member writer out of a stored definition (nil for none).
// A definition that does not parse opens nowhere, so it needs no writer.
func writerOf(def json.RawMessage) *Writer {
	var d inlineDefinition
	if err := json.Unmarshal(def, &d); err != nil {
		return nil
	}
	return d.WrittenBy
}

// lenderOf reads the member who set lend_to out of a stored definition (nil
// for none).
func lenderOf(def json.RawMessage) *Writer {
	var d inlineDefinition
	if err := json.Unmarshal(def, &d); err != nil {
		return nil
	}
	return d.LentBy
}
