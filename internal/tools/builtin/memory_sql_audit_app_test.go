package builtin

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A workspace program's SQL call runs inside its run, so it carries the run's
// id; its audit record must still say it came from the program (RFC IO §4.6),
// not from the run's model.
func TestSqlAudit_AppTransportIsNotRun(t *testing.T) {
	sink := &recordingSink{}
	m := &Memory{SqlAudit: sink}
	ctx := tools.WithRunID(authz.WithTransport(context.Background(), "http"), "run-app-1")
	ctx = tools.WithAppCall(ctx, &tools.AppCall{Tool: "Memory"})

	m.auditSql(ctx, "sql_exec", "user", "u1", "INSERT INTO t VALUES (1)", 1, 2, nil)

	if len(sink.evs) != 1 {
		t.Fatalf("recorded %d events, want 1", len(sink.evs))
	}
	if got := sink.evs[0].SqlTransport; got != "app" {
		t.Errorf("SqlTransport = %q, want app", got)
	}

	// The run's own call keeps "run".
	m.auditSql(tools.WithRunID(context.Background(), "run-app-1"), "sql_exec", "user", "u1", "SELECT 1", 1, 2, nil)
	if got := sink.evs[1].SqlTransport; got != "run" {
		t.Errorf("a model's call: SqlTransport = %q, want run", got)
	}
}
