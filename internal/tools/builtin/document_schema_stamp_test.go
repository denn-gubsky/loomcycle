package builtin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

// migrationPlumbing are the functions a migration calls to run a statement. They
// decide how a statement is sent, not which, so they are not part of the hash.
var migrationPlumbing = map[string]bool{
	"exec": true, "query": true, "execTxn": true, "queryTxn": true, "withSqlTxn": true, "docSQL": true,
	"sqlRead": true, "reensureSchema": true, "ensureSchema": true, "asStr": true, "asInt": true,
	"schemaMissing": true, "writesForbidden": true, "isProvisioning": true,
}

// migrationSources returns, by name, the source (comments and layout aside) of
// every migration, of quarantineUntrustedRoles, and of each function, constant
// and variable of this package they reach.
func migrationSources(t *testing.T) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	decls := map[string][]ast.Node{}
	for _, f := range pkgs["builtin"].Files {
		for _, dcl := range f.Decls {
			switch x := dcl.(type) {
			case *ast.FuncDecl:
				if x.Recv != nil {
					star, ok := x.Recv.List[0].Type.(*ast.StarExpr)
					if !ok {
						continue
					}
					if id, ok := star.X.(*ast.Ident); !ok || id.Name != "Document" {
						continue // another type's method of the same name
					}
				}
				decls[x.Name.Name] = append(decls[x.Name.Name], x)
			case *ast.GenDecl:
				if x.Tok != token.CONST && x.Tok != token.VAR {
					continue
				}
				for _, sp := range x.Specs {
					for _, n := range sp.(*ast.ValueSpec).Names {
						if n.Name == "_" {
							continue
						}
						decls[n.Name] = append(decls[n.Name], sp)
					}
				}
			}
		}
	}
	queue := []string{"quarantineUntrustedRoles", "provisionTables"}
	for _, m := range docMigrations() {
		if len(decls[m.name]) == 0 {
			t.Fatalf("migration %q names no method of Document", m.name)
		}
		queue = append(queue, m.name)
	}
	out := map[string]string{}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if _, done := out[name]; done || migrationPlumbing[name] || name == "docMigrationsSum" {
			continue
		}
		var src []string
		for _, n := range decls[name] {
			var b bytes.Buffer
			if err := printer.Fprint(&b, token.NewFileSet(), n); err != nil {
				t.Fatal(err)
			}
			src = append(src, strings.Join(strings.Fields(b.String()), " "))
			ast.Inspect(n, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && len(decls[id.Name]) > 0 {
					queue = append(queue, id.Name)
				}
				return true
			})
		}
		sort.Strings(src)
		out[name] = strings.Join(src, "\n")
	}
	return out
}

// A changed migration must change the stamp, or a scope stamped before the change
// never gets it.
func TestDocSchemaStamp_MigrationsSumIsCurrent(t *testing.T) {
	srcs := migrationSources(t)
	names := make([]string, 0, len(srcs))
	for n := range srcs {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		h.Write([]byte(n + "\n" + srcs[n] + "\n"))
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != docMigrationsSum {
		t.Errorf("a document migration (or something it uses) changed: set docMigrationsSum in document_schema_stamp.go to\n%q\nso that every scope is provisioned once more.\nCovered: %s", got, strings.Join(names, " "))
	}
}

func TestDocSchemaStamp_TiersDiffer(t *testing.T) {
	if a, b := docSchemaStamp("sqlite"), docSchemaStamp("postgres"); a == "" || a == b {
		t.Errorf("stamps %q and %q: want two different ones", a, b)
	}
}

// secondProcess is another process on the same database: its memos are empty.
func secondProcess(t *testing.T, d *Document) *Document {
	t.Helper()
	m, err := sqlmem.NewPostgres(t.Context(), sqlmem.Config{PgDSN: os.Getenv("LOOMCYCLE_TEST_SQLMEM_PG_DSN"), StatementTimeoutMS: 30000, MaxRows: 10000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return &Document{Store: d.Store, SqlMem: m, Bus: d.Bus}
}

// An index only provisioning makes tells whether provisioning ran: dropped, it
// stays gone in a second process that trusts the stamp, and comes back in one
// that does not.
func TestDocSchemaStamp_ASecondProcessSkipsProvisioning(t *testing.T) {
	d, ctx := pgDocumentOrSkip(t)
	out, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Stamped"}`)
	if r.IsError {
		t.Fatal(r.Text)
	}
	read := `{"op":"get_document","scope":"user","id":"` + out["document_id"].(string) + `"}`
	key, _, _ := d.resolveScope(ctx, "user")
	hasIndex := func() bool {
		t.Helper()
		res, err := d.docSQL().Query(ctx, key, `SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'chunk_tags_tag'`, nil)
		if err != nil {
			t.Fatal(err)
		}
		return asInt(res.Rows[0][0]) == 1
	}
	if !hasIndex() {
		t.Fatal("the index is missing before the test began")
	}
	if _, err := d.docSQL().Exec(ctx, key, `DROP INDEX chunk_tags_tag`, nil, 0); err != nil {
		t.Fatal(err)
	}

	second := secondProcess(t, d)
	if _, r := docExec(t, second, ctx, read); r.IsError {
		t.Fatal(r.Text)
	}
	if hasIndex() {
		t.Error("a second process provisioned a stamped scope again")
	}

	second.SqlMem.ForgetEnsured(key)
	if _, r := docExec(t, second, ctx, read); r.IsError {
		t.Fatal(r.Text)
	}
	if !hasIndex() {
		t.Error("ForgetEnsured did not overrule the stamp")
	}
}

// A stamp that vouches for a table which is gone heals itself.
func TestDocSchemaStamp_AMissingTableIsMadeAgain(t *testing.T) {
	d, ctx := pgDocumentOrSkip(t)
	out, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Stamped"}`)
	if r.IsError {
		t.Fatal(r.Text)
	}
	key, _, _ := d.resolveScope(ctx, "user")
	if _, err := d.docSQL().Exec(ctx, key, `DROP TABLE document_tags`, nil, 0); err != nil {
		t.Fatal(err)
	}
	second := secondProcess(t, d)
	if _, r := docExec(t, second, ctx, `{"op":"get_document","scope":"user","id":"`+out["document_id"].(string)+`"}`); r.IsError {
		t.Errorf("get_document over a missing table: %s", r.Text)
	}
}
