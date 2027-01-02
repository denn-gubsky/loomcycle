package sqlmem

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// SchemaTemplates lets tests create a scope's document tables by copying a file.
//
// A new scope runs the Document tool's whole DDL and every migration, about a
// hundred statements, which was 39% of the processor time of the tests in
// internal/tools/builtin. With templates the first new scope of the process
// still does that; its empty file is kept under the schema's stamp, and each
// later new scope starts as a copy of it.
//
// It is for tests, as Config.NoFlush is: production keeps no template, because a
// scope is created once there. A scope with a file of either plane is never
// touched, so moves, migrations and reopened files take the ordinary way.
type SchemaTemplates struct {
	mu sync.Mutex
	// files is a document file's content by the stamp it was provisioned at.
	files map[string][]byte
	// fresh names the document files whose provisioning under way began with no
	// file at all, by path: only such a file is empty enough to copy.
	fresh map[string]struct{}
}

// NewSchemaTemplates returns an empty set, to share between Managers.
func NewSchemaTemplates() *SchemaTemplates {
	return &SchemaTemplates{files: map[string][]byte{}, fresh: map[string]struct{}{}}
}

// scopeFromTemplate writes the stamp's template as the key's document file when
// the scope has no file yet. false means the caller provisions it.
func (b *sqliteBackend) scopeFromTemplate(key ScopeKey, stamp string) (bool, error) {
	agentPath, docPath, err := key.planeFiles(b.cfg.Root)
	if err != nil {
		return false, err
	}
	// Under b.mu no handle can create either file between the look and the write.
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range []string{agentPath, docPath} {
		if _, open := b.open[p]; open {
			return false, nil
		}
		if there, err := statExists(p); err != nil || there {
			return false, err
		}
	}
	t := b.cfg.SchemaTemplates
	t.mu.Lock()
	defer t.mu.Unlock()
	file, ok := t.files[stamp]
	if !ok {
		t.fresh[docPath] = struct{}{}
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(docPath), 0o700); err != nil {
		return false, err
	}
	if err := os.WriteFile(docPath, file, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// saveTemplate keeps the key's document file as the stamp's template, if that
// file was new when its provisioning began.
func (b *sqliteBackend) saveTemplate(ctx context.Context, key ScopeKey, stamp string) error {
	_, docPath, err := key.planeFiles(b.cfg.Root)
	if err != nil {
		return err
	}
	t := b.cfg.SchemaTemplates
	t.mu.Lock()
	_, fresh := t.fresh[docPath]
	delete(t.fresh, docPath)
	t.mu.Unlock()
	if !fresh {
		return nil
	}
	db, err := b.acquire(docPath)
	if err != nil {
		return err
	}
	defer b.release(docPath)
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	var file []byte
	if err := conn.Raw(func(c any) error {
		s, ok := c.(interface{ Serialize() ([]byte, error) })
		if !ok {
			return errors.New("the driver cannot serialize a database")
		}
		file, err = s.Serialize()
		return err
	}); err != nil {
		return fmt.Errorf("sqlmem: keep the schema template: %w", err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.files[stamp] = file
	return nil
}
