package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// failingRotation fails chosen store calls of one rotation, and cancels the
// caller's ctx with the failure, as a dropped request does.
type failingRotation struct {
	store.Store
	prior  string
	cancel context.CancelFunc

	failCreate bool // the insert commits and reports an error
	failEnd    bool // ending prior fails
	endCommits bool // … though it was written
	stuck      bool // ending the replacement fails too
	failGets   int  // reads of prior that fail after that; -1 for all
	named      bool // the error must name the replacement

	replacement *string
	gets        *int
}

var errStoreGone = errors.New("connection lost")

func (s failingRotation) OperatorTokenDefCreate(ctx context.Context, row store.OperatorTokenDefRow) (store.OperatorTokenDefRow, error) {
	out, err := s.Store.OperatorTokenDefCreate(ctx, row)
	*s.replacement = row.DefID
	if err == nil && s.failCreate {
		s.cancel()
		return store.OperatorTokenDefRow{}, errStoreGone
	}
	return out, err
}

func (s failingRotation) OperatorTokenDefGet(ctx context.Context, defID string) (store.OperatorTokenDefRow, error) {
	// Only a read after the replacement exists: rotate by name reads none before.
	if defID == s.prior && *s.replacement != "" {
		*s.gets++
		if s.failGets < 0 || *s.gets <= s.failGets {
			return store.OperatorTokenDefRow{}, errStoreGone
		}
	}
	return s.Store.OperatorTokenDefGet(ctx, defID)
}

// end runs write for defID unless this rotation fails there.
func (s failingRotation) end(ctx context.Context, defID string, write func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if defID != s.prior {
		if s.stuck {
			return errStoreGone
		}
		return write()
	}
	if !s.failEnd {
		return write()
	}
	if s.endCommits {
		if err := write(); err != nil {
			return err
		}
	}
	s.cancel()
	return errStoreGone
}

func (s failingRotation) OperatorTokenDefSetRetiredAt(ctx context.Context, defID string, at time.Time) error {
	return s.end(ctx, defID, func() error { return s.Store.OperatorTokenDefSetRetiredAt(ctx, defID, at) })
}

func (s failingRotation) OperatorTokenDefRetireKeepingAdmin(ctx context.Context, defID string, at time.Time, m store.TokenHashMatch) (bool, error) {
	ok := false
	err := s.end(ctx, defID, func() (err error) {
		ok, err = s.Store.OperatorTokenDefRetireKeepingAdmin(ctx, defID, at, m)
		return err
	})
	return ok && err == nil, err
}

// A rotation that fails after its replacement was stored must not leave that
// replacement valid: its secret was never shown to anyone.
func TestOperatorTokenDef_AFailedRotationLeavesOnlyThePriorToken(t *testing.T) {
	create := map[string]string{
		"admin":    `{"op":"create","name":"ops","tenant_id":"acme","subject":"ops","scopes":["substrate:admin"]}`,
		"plain":    `{"op":"create","name":"ops","tenant_id":"acme","subject":"ops","scopes":["runs:create"]}`,
		"expiring": `{"op":"create","name":"ops","tenant_id":"acme","subject":"ops","scopes":["runs:create"],"ttl_seconds":3600}`,
	}
	for step, fail := range map[string]failingRotation{
		"insert reports an error": {failCreate: true},
		"ending prior fails":      {failEnd: true},
	} {
		for kind, in := range create {
			t.Run(step+"/"+kind, func(t *testing.T) {
				tool, ctx, st, cleanup := operatorTokenDefFixture(t)
				defer cleanup()
				prior := mustOp(t, tool, ctx, in)
				replacement := rotateFailing(t, tool, ctx, st, fail, prior["def_id"].(string), true)

				row, err := st.OperatorTokenDefGet(ctx, replacement)
				if err != nil || row.RetiredAt.IsZero() || row.RetiredAt.After(time.Now()) {
					t.Errorf("the replacement ends at %v (err %v), want already ended", row.RetiredAt, err)
				}
				// The lookup a bearer goes through.
				old, err := st.OperatorTokenDefGetByTokenHash(ctx, tool.Hasher.Hash(prior["token"].(string)))
				if err != nil || old.DefID != prior["def_id"] || !old.RetiredAt.IsZero() {
					t.Errorf("the prior token = %q, retired_at %v, err %v; want it live as before", old.DefID, old.RetiredAt, err)
				}
				tool.Store = st
				mustOp(t, tool, ctx, `{"op":"rotate","name":"ops"}`)
			})
		}
	}
}

// The write that ends the prior token may commit and still report an error.
// Withdrawing the replacement then would leave no token at all, so the
// rotation is reported as the success it is.
func TestOperatorTokenDef_ARotationWhoseLastWriteCommittedSucceeds(t *testing.T) {
	for name, tc := range map[string]struct {
		scope    string
		failGets int
	}{
		"admin":                 {"substrate:admin", 0},
		"plain":                 {"runs:create", 0},
		"plain, two reads fail": {"runs:create", 2},
	} {
		t.Run(name, func(t *testing.T) {
			tool, ctx, st, cleanup := operatorTokenDefFixture(t)
			defer cleanup()
			prior := mustOp(t, tool, ctx, `{"op":"create","name":"ops","tenant_id":"acme","subject":"ops","scopes":["`+tc.scope+`"]}`)
			replacement := rotateFailing(t, tool, ctx, st, failingRotation{failEnd: true, endCommits: true, failGets: tc.failGets}, prior["def_id"].(string), false)
			row, err := st.OperatorTokenDefGet(ctx, replacement)
			if err != nil || !row.RetiredAt.IsZero() {
				t.Errorf("the replacement ends at %v (err %v), want it live", row.RetiredAt, err)
			}
		})
	}
}

// The fault that lost the write's answer can fail the read as well. The prior
// token may then have ended, so the replacement is kept and the error says so:
// withdrawing it would lock the owner out.
func TestOperatorTokenDef_AnUnreadablePriorKeepsTheReplacement(t *testing.T) {
	for _, scope := range []string{"substrate:admin", "runs:create"} {
		t.Run(scope, func(t *testing.T) {
			tool, ctx, st, cleanup := operatorTokenDefFixture(t)
			defer cleanup()
			tool.rotationCleanup = 200 * time.Millisecond
			prior := mustOp(t, tool, ctx, `{"op":"create","name":"ops","tenant_id":"acme","subject":"ops","scopes":["`+scope+`"]}`)["def_id"].(string)
			replacement := rotateFailing(t, tool, ctx, st, failingRotation{failEnd: true, endCommits: true, failGets: -1, named: true}, prior, true)
			row, err := st.OperatorTokenDefGet(ctx, replacement)
			if err != nil || !row.RetiredAt.IsZero() {
				t.Errorf("the replacement ends at %v (err %v), want it live: the prior token has ended", row.RetiredAt, err)
			}
			if row, err := st.OperatorTokenDefGet(ctx, prior); err != nil || row.RetiredAt.IsZero() {
				t.Errorf("the prior token has no end (err %v): the test did not commit that write", err)
			}
			// What the error tells the operator to do works.
			tool.Store = st
			mustOp(t, tool, ctx, `{"op":"rotate","def_id":"`+replacement+`"}`)
		})
	}
}

// When the replacement cannot be withdrawn either, the error names it.
func TestOperatorTokenDef_AReplacementThatCannotBeWithdrawnIsNamed(t *testing.T) {
	for step, fail := range map[string]failingRotation{
		"insert reports an error": {failCreate: true, stuck: true, named: true},
		"ending prior fails":      {failEnd: true, stuck: true, named: true},
	} {
		t.Run(step, func(t *testing.T) {
			tool, ctx, st, cleanup := operatorTokenDefFixture(t)
			defer cleanup()
			prior := mustOp(t, tool, ctx, `{"op":"create","name":"ops","tenant_id":"acme","subject":"ops","scopes":["substrate:admin"]}`)
			replacement := rotateFailing(t, tool, ctx, st, fail, prior["def_id"].(string), true)
			// It is live, so the caller must be able to do as the error says.
			tool.Store = st
			mustOp(t, tool, ctx, `{"op":"retire","def_id":"`+replacement+`"}`)
		})
	}
}

// rotateFailing rotates the token named ops through fail and returns the
// replacement's def_id. The result must be an error, or the new secret, as
// wantErr says; an error never carries a secret.
func rotateFailing(t *testing.T, tool *OperatorTokenDef, ctx context.Context, st store.Store, fail failingRotation, prior string, wantErr bool) string {
	t.Helper()
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var replacement string
	var gets int
	fail.gets = &gets
	fail.Store, fail.prior, fail.cancel, fail.replacement = st, prior, cancel, &replacement
	tool.Store = fail
	res, err := tool.Execute(callCtx, json.RawMessage(`{"op":"rotate","name":"ops"}`))
	if err != nil {
		t.Fatal(err)
	}
	if replacement == "" {
		t.Fatal("the rotation never stored a replacement")
	}
	if res.IsError != wantErr || strings.Contains(res.Text, `"token"`) == wantErr {
		t.Fatalf("is_error=%v, want %v: %s", res.IsError, wantErr, res.Text)
	}
	if fail.named && !strings.Contains(res.Text, replacement) {
		t.Errorf("the error does not name the replacement %q: %s", replacement, res.Text)
	}
	return replacement
}
