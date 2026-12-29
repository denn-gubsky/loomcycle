package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// One entry of the contract table, which is at its length limit. Each test
// uses a credential of its own.
func testCredentialDefConditionalWrites(t *testing.T, s store.Store) {
	t.Run("PutIfMissingRowIsNotFound", func(t *testing.T) { testCredentialDefPutIfMissingRowIsNotFound(t, s) })
	t.Run("InsertRefusesATakenName", func(t *testing.T) { testCredentialDefInsertRefusesATakenName(t, s) })
	t.Run("ReplaceAndDeleteIfNeedTheRowAsRead", func(t *testing.T) { testCredentialDefReplaceAndDeleteIfNeedTheRowAsRead(t, s) })
	t.Run("HaveOneWinner", func(t *testing.T) { testCredentialDefConditionalWritesHaveOneWinner(t, s) })
	t.Run("TakeTheRowAWriteAnsweredAsRead", func(t *testing.T) { testCredentialDefTakesTheRowAWriteAnsweredAsRead(t, s) })
	t.Run("AnOAuthConnectWritesOverItsOwnWrite", func(t *testing.T) { testOAuthConnectWritesOverItsOwnWrite(t, s) })
	t.Run("AnswerTheStoredTimes", func(t *testing.T) { testCredentialDefWritesAnswerTheStoredTimes(t, s) })
	t.Run("EngineAnswersTheStoredTimes", func(t *testing.T) { testCredentialDefEngineWritesAnswerTheStoredTimes(t, s) })
}

// A create-only credential write lands once: the second writer is told, and
// what the first wrote stays.
func testCredentialDefInsertRefusesATakenName(t *testing.T, s store.Store) {
	ctx := context.Background()
	first := mkCredentialDef("t", "user", "ana", "forge", "first")
	first.PlacedBy = "op"
	if _, ok, err := s.CredentialDefInsert(ctx, first); err != nil || !ok {
		t.Fatalf("insert: ok=%v err=%v, want written", ok, err)
	}
	if _, ok, err := s.CredentialDefInsert(ctx, mkCredentialDef("t", "user", "ana", "forge", "second")); err != nil || ok {
		t.Fatalf("insert over a taken name: ok=%v err=%v, want refused", ok, err)
	}
	got, err := s.CredentialDefGet(ctx, "t", "user", "ana", "forge")
	if err != nil {
		t.Fatal(err)
	}
	if !jsonEqual(got.Definition, string(first.Definition)) || got.PlacedBy != "op" {
		t.Errorf("row after a refused insert: %s placed by %q, want the first one", got.Definition, got.PlacedBy)
	}
	// The name is taken in its own bucket only.
	if _, ok, err := s.CredentialDefInsert(ctx, mkCredentialDef("t", "user", "bob", "forge", "bobs")); err != nil || !ok {
		t.Errorf("insert in another user's scope: ok=%v err=%v, want written", ok, err)
	}
}

// Replace and DeleteIf act only on the row as it was read. Each field they
// compare is made to differ in turn; the row then stays as it is.
func testCredentialDefReplaceAndDeleteIfNeedTheRowAsRead(t *testing.T, s store.Store) {
	ctx := context.Background()
	put := mkCredentialDef("t", "agent", "x", "forge", "v1")
	put.PlacedBy, put.LendTo = "op", []string{"x/child"}
	if _, err := s.CredentialDefPut(ctx, put); err != nil {
		t.Fatal(err)
	}
	get := func() credentialdef.Row {
		t.Helper()
		r, err := s.CredentialDefGet(ctx, "t", "agent", "x", "forge")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	read := get()
	next := mkCredentialDef("t", "agent", "x", "forge", "v2")

	differ := func(edit func(*credentialdef.Row)) credentialdef.Row {
		r := read
		edit(&r)
		return r
	}
	definition := differ(func(r *credentialdef.Row) { r.Definition = json.RawMessage(`{"value":"other"}`) })
	owner := differ(func(r *credentialdef.Row) { r.PlacedBy = "" })
	lend := differ(func(r *credentialdef.Row) { r.LendTo = nil })
	for name, prev := range map[string]credentialdef.Row{"definition": definition, "placed_by": owner, "lend_to": lend} {
		if _, ok, err := s.CredentialDefReplace(ctx, next, prev); err != nil || ok {
			t.Errorf("replace with another %s: ok=%v err=%v, want refused", name, ok, err)
		}
	}
	for name, prev := range map[string]credentialdef.Row{"definition": definition, "placed_by": owner} {
		if ok, err := s.CredentialDefDeleteIf(ctx, prev); err != nil || ok {
			t.Errorf("delete with another %s: ok=%v err=%v, want refused", name, ok, err)
		}
	}
	if got := get(); !jsonEqual(got.Definition, string(read.Definition)) || got.PlacedBy != "op" || len(got.LendTo) != 1 {
		t.Fatalf("a refused write changed the row: %+v", got)
	}

	if _, ok, err := s.CredentialDefReplace(ctx, next, read); err != nil || !ok {
		t.Fatalf("replace over the row as read: ok=%v err=%v, want written", ok, err)
	}
	got := get()
	if !jsonEqual(got.Definition, string(next.Definition)) || got.PlacedBy != "" || got.LendTo != nil || !got.CreatedAt.Equal(read.CreatedAt) {
		t.Errorf("after replace: %+v, want the new definition, no placer, no lend, created_at kept", got)
	}
	if ok, err := s.CredentialDefDeleteIf(ctx, got); err != nil || !ok {
		t.Fatalf("delete of the row as read: ok=%v err=%v, want deleted", ok, err)
	}
	// Gone: neither creates it again nor fails.
	if _, ok, err := s.CredentialDefReplace(ctx, next, got); err != nil || ok {
		t.Errorf("replace of a deleted row: ok=%v err=%v, want refused", ok, err)
	}
	if ok, err := s.CredentialDefDeleteIf(ctx, got); err != nil || ok {
		t.Errorf("delete of a deleted row: ok=%v err=%v, want refused", ok, err)
	}
}

// Of writers racing with one read, or for one name, exactly one lands.
func testCredentialDefConditionalWritesHaveOneWinner(t *testing.T, s store.Store) {
	ctx := context.Background()
	race := func(name string, write func(i int) (bool, error)) {
		t.Helper()
		var wins atomic.Int32
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				if ok, err := write(i); err != nil {
					t.Errorf("racing %s: %v", name, err)
				} else if ok {
					wins.Add(1)
				}
			})
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Errorf("%s: %d racing writers landed, want exactly 1", name, wins.Load())
		}
	}
	row := func(i int) credentialdef.Row {
		return mkCredentialDef("t", "tenant", "", "raced", fmt.Sprintf("writer-%d", i))
	}
	read := func() credentialdef.Row {
		t.Helper()
		r, err := s.CredentialDefGet(ctx, "t", "tenant", "", "raced")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	race("insert", func(i int) (bool, error) {
		_, ok, err := s.CredentialDefInsert(ctx, row(i))
		return ok, err
	})
	prev := read()
	race("replace", func(i int) (bool, error) {
		_, ok, err := s.CredentialDefReplace(ctx, row(i+8), prev)
		return ok, err
	})
	// Writers that change only whom it is lent to race like any other.
	prev = read()
	race("lend", func(i int) (bool, error) {
		next := prev
		next.LendTo = []string{fmt.Sprintf("child-%d", i)}
		_, ok, err := s.CredentialDefReplace(ctx, next, prev)
		return ok, err
	})
	prev = read()
	race("delete", func(int) (bool, error) { return s.CredentialDefDeleteIf(ctx, prev) })
}
