package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// bodyWriterRace is one writer of chunk bodies other than update_chunk. Writer A is
// held just before its body write (the first chunk-body write whose value holds
// marker; "" takes its first body write) while update_chunk runs on the chunk.
type bodyWriterRace struct {
	name   string
	marker string
	// prepare makes what A writes over and returns A, plus the chunk update_chunk
	// writes (looked up when A is held, since a creator makes it).
	prepare func(t *testing.T, d *Document, ctx context.Context) (writeA func() error, chunkID func() string)
}

func bodyWriterRaces() []bodyWriterRace {
	sqlChunk := func(t *testing.T, d *Document, ctx context.Context, where string, args ...any) func() string {
		return func() string {
			key, _, err := d.resolveScope(ctx, "user")
			if err != nil {
				return ""
			}
			res, err := d.query(ctx, key, `SELECT id FROM chunks WHERE `+where, args...)
			if err != nil || len(res.Rows) == 0 {
				return ""
			}
			return asStr(res.Rows[0][0])
		}
	}
	return []bodyWriterRace{
		{name: "upsert_chunk", marker: "from writer A", prepare: func(t *testing.T, d *Document, ctx context.Context) (func() error, func() string) {
			doc := newEntityDoc(t, d, ctx)
			upsert := func(body string) (map[string]any, error) {
				out, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"upsert_chunk","scope":"user","document_id":%q,"natural_key":"memory/fact/raced","title":"Raced","body":%q,"type":"fact","subject":"Raced"}`, doc, body))
				if r.IsError {
					return nil, errors.New(r.Text)
				}
				return out, nil
			}
			out, err := upsert("original")
			if err != nil {
				t.Fatalf("upsert_chunk: %v", err)
			}
			id := asStr(out["id"])
			return func() error { _, err := upsert("from writer A"); return err }, func() string { return id }
		}},
		{name: "set_asset", marker: "from writer A", prepare: func(t *testing.T, d *Document, ctx context.Context) (func() error, func() string) {
			id := racedChunk(t, d, ctx)
			return func() error {
				_, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"set_asset","scope":"user","id":%q,"media_type":"image/png","filename":"from writer A.png","data":"iVBORw0KGgo="}`, id))
				if r.IsError {
					return errors.New(r.Text)
				}
				return nil
			}, func() string { return id }
		}},
		{name: "revise_provenance", marker: "from writer A", prepare: func(t *testing.T, d *Document, ctx context.Context) (func() error, func() string) {
			id := racedChunk(t, d, ctx)
			key, mscope := racedScope(t, d, ctx)
			return func() error {
				_, err := d.reviseProvenance(ctx, key, mscope, id, map[string]any{"source_url": "from writer A"})
				return err
			}, func() string { return id }
		}},
		{name: "ontology_rewrite_entry", marker: "from writer A", prepare: func(t *testing.T, d *Document, ctx context.Context) (func() error, func() string) {
			id := racedChunk(t, d, ctx)
			key, mscope := racedScope(t, d, ctx)
			row, _, err := d.getChunkRow(ctx, key, id)
			if err != nil {
				t.Fatalf("chunk row: %v", err)
			}
			return func() error {
				ok, err := d.rewriteEntryBody(ctx, renameScope{key: key, mscope: mscope}, row, id, "from writer A", nil)
				if err == nil && !ok {
					err = errors.New("rewriteEntryBody wrote nothing")
				}
				return err
			}, func() string { return id }
		}},
		{name: "ontology_classification_record", marker: "from writer A", prepare: func(t *testing.T, d *Document, ctx context.Context) (func() error, func() string) {
			id := racedChunk(t, d, ctx)
			key, mscope := racedScope(t, d, ctx)
			edit := func(json.RawMessage) (json.RawMessage, bool) {
				return json.RawMessage(`{"applied_type":"from writer A"}`), true
			}
			return func() error {
				n, err := d.rewriteClassificationRecord(ctx, renameScope{key: key, mscope: mscope}, id, edit)
				if err == nil && n != 1 {
					err = errors.New("rewriteClassificationRecord wrote nothing")
				}
				return err
			}, func() string { return id }
		}},
		{name: "create_chunk", marker: "from writer A", prepare: func(t *testing.T, d *Document, ctx context.Context) (func() error, func() string) {
			out, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`)
			if r.IsError {
				t.Fatalf("create_document: %s", r.Text)
			}
			doc := asStr(out["document_id"])
			return func() error {
				_, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"fresh","body":"from writer A"}`, doc))
				if r.IsError {
					return errors.New(r.Text)
				}
				return nil
			}, sqlChunk(t, d, ctx, `title = ?`, "fresh")
		}},
		{name: "create_document", marker: "", prepare: func(t *testing.T, d *Document, ctx context.Context) (func() error, func() string) {
			return func() error {
				_, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Fresh"}`)
				if r.IsError {
					return errors.New(r.Text)
				}
				return nil
			}, sqlChunk(t, d, ctx, `title = ? AND parent_id IS NULL`, "Fresh")
		}},
		{name: "import_md", marker: "from writer A", prepare: func(t *testing.T, d *Document, ctx context.Context) (func() error, func() string) {
			return func() error {
				_, r := docExec(t, d, ctx, `{"op":"import_md","scope":"user","markdown":"# Imported\n\nfrom writer A\n"}`)
				if r.IsError {
					return errors.New(r.Text)
				}
				return nil
			}, sqlChunk(t, d, ctx, `title = ? AND parent_id IS NULL`, "Imported")
		}},
	}
}

func racedChunk(t *testing.T, d *Document, ctx context.Context) string {
	t.Helper()
	out, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`)
	if r.IsError {
		t.Fatalf("create_document: %s", r.Text)
	}
	c, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"s","body":"original"}`, asStr(out["document_id"])))
	if r.IsError {
		t.Fatalf("create_chunk: %s", r.Text)
	}
	return asStr(c["id"])
}

func racedScope(t *testing.T, d *Document, ctx context.Context) (key sqlmem.ScopeKey, mscope store.MemoryScope) {
	t.Helper()
	key, mscope, err := d.resolveScope(ctx, "user")
	if err != nil {
		t.Fatalf("scope: %v", err)
	}
	return key, mscope
}

// updateAtCurrentRevision runs update_chunk on id at the revision get_chunk reports,
// and says what went wrong ("" when nothing did). Safe off the test goroutine.
func updateAtCurrentRevision(t *testing.T, d *Document, ctx context.Context, id, body string) string {
	if id == "" {
		return "the chunk to update was not found"
	}
	got, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, id))
	if r.IsError {
		return "get_chunk: " + r.Text
	}
	_, r = docExec(t, d, ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"revision":%d,"body":%q}`,
		id, int(got["revision"].(float64)), body))
	if r.IsError {
		return "update_chunk: " + r.Text
	}
	return ""
}

// TestChunkBodyWriter_NeverOverwritesAConcurrentUpdate: while another writer of a
// chunk's body is between its row write and its body write, update_chunk reads the
// chunk and updates it. That update holds the newest revision, so its body is the
// one the chunk keeps; the other writer's late body must not overwrite it (code
// review 2026-11-29, F-5, for the writers #3174 left out).
func TestChunkBodyWriter_NeverOverwritesAConcurrentUpdate(t *testing.T) {
	for _, c := range bodyWriterRaces() {
		t.Run(c.name, func(t *testing.T) {
			d, ctx, _ := documentFixture(t)
			assertBodyWriterKeepsTheUpdate(t, d, ctx, c)
		})
	}
}

// TestChunkBodyWriters_NeverOverwriteAConcurrentUpdatePostgres is the same on the
// Postgres tier, where the lease and the row writes run on another engine.
func TestChunkBodyWriters_NeverOverwriteAConcurrentUpdatePostgres(t *testing.T) {
	for _, c := range bodyWriterRaces() {
		t.Run(c.name, func(t *testing.T) {
			d, ctx := pgDocumentOrSkip(t)
			assertBodyWriterKeepsTheUpdate(t, d, ctx, c)
		})
	}
}

func assertBodyWriterKeepsTheUpdate(t *testing.T, d *Document, ctx context.Context, c bodyWriterRace) {
	t.Helper()
	writeA, chunkID := c.prepare(t, d, ctx)
	bDone := make(chan string, 1)
	inner := d.Store
	w := &beforeBodyWrite{Store: inner, marker: c.marker}
	w.hook = func() {
		// update_chunk runs beside A; A waits for it to finish, or to be held back,
		// before writing its own body.
		go func() { bDone <- updateAtCurrentRevision(t, d, ctx, chunkID(), "from writer B") }()
		select {
		case msg := <-bDone:
			bDone <- msg
		case <-time.After(500 * time.Millisecond):
		}
	}
	d.Store = w
	err := writeA()
	var msg string
	select {
	case msg = <-bDone:
	case <-time.After(30 * time.Second):
		msg = "never finished"
	}
	d.Store = inner
	if err != nil {
		t.Fatalf("writer A: %v", err)
	}
	if msg != "" {
		t.Fatalf("update_chunk beside writer A: %s", msg)
	}
	got, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, chunkID()))
	if r.IsError {
		t.Fatalf("get_chunk: %s", r.Text)
	}
	if got["body"] != "from writer B" {
		t.Errorf("chunk = revision %v body %q, want update_chunk's body (it holds the newest revision)", got["revision"], got["body"])
	}
}

// TestUpdateChunk_LeavesNoBodyForAChunkDeletedMeanwhile: delete_chunk removes a chunk
// while update_chunk on it is between its revision claim and its body write. The
// late body must not outlive the row: an orphan body is unreachable and holds the
// deleted text until the dead-link sweeper finds it.
func TestUpdateChunk_LeavesNoBodyForAChunkDeletedMeanwhile(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	id := racedChunk(t, d, ctx)
	key, mscope := racedScope(t, d, ctx)
	got, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, id))
	if r.IsError {
		t.Fatalf("get_chunk: %s", r.Text)
	}
	inner := d.Store
	w := &beforeBodyWrite{Store: inner, marker: "from the update"}
	w.hook = func() {
		if _, r := docExec(t, d, withHardRemoval(ctx), fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, id)); r.IsError {
			t.Errorf("delete_chunk: %s", r.Text)
		}
	}
	d.Store = w
	docExec(t, d, ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"revision":%d,"body":"from the update"}`,
		id, int(got["revision"].(float64))))
	d.Store = inner

	_, err := d.Store.MemoryGet(ctx, direntTenant(ctx), mscope, docMemScopeID(mscope, key), chunkBodyKey(id))
	var nf *store.ErrNotFound
	if !asNotFound(err, &nf) {
		t.Errorf("body of the deleted chunk: err = %v, want not found (an orphan body outlived its row)", err)
	}
}
