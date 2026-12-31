package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

// sqlmemUsage is the `loomcycle sqlmem` help text.
const sqlmemUsage = `Usage: loomcycle sqlmem <verb> [flags]

Verbs (Postgres SQL Memory only; run with EVERY loomcycle server that uses the
SQL Memory database stopped):

  migrate-names            move every scope from the legacy role and schema
                           names to this installation's own names (RFC HY)
  migrate-names --down     move them back to the legacy names (before a
                           downgrade to a version without per-installation names)
  new-installation         give a copied SQL Memory database its own
                           installation id, names and roles
  drop-empty-profiles      drop the scope of every user that holds only a User
                           Profile nobody has edited; a dry run unless --apply
                           (its own flags: drop-empty-profiles -h)

Flags:
  --dsn <dsn>       the SQL Memory database (admin role), else
  --config <yaml>   the server's config stack (storage.sqlmem_pg_dsn), else
                    LOOMCYCLE_SQLMEM_PG_DSN
  --force-stale     clear live-server markers older than a minute (servers
                    that crashed) instead of refusing; a live server always
                    refuses
`

// RunSqlmem is `loomcycle sqlmem`.
func RunSqlmem(args []string, version string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stderr, sqlmemUsage)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "migrate-names", "new-installation":
	default:
		return fail(stderr, "unknown sqlmem verb %q (want migrate-names | new-installation | drop-empty-profiles)", verb)
	}
	fs := flag.NewFlagSet("sqlmem "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPaths := configFlag(fs, "path to a config YAML, as the server is given it (repeatable; alternative to --dsn)")
	dsn := fs.String("dsn", "", "SQL Memory Postgres DSN (overrides yaml/env)")
	forceStale := fs.Bool("force-stale", false, "clear stale live-server markers instead of refusing")
	down := false
	if verb == "migrate-names" {
		fs.BoolVar(&down, "down", false, "move the scopes back to the legacy names")
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	resolved, err := loadSqlmemDSN(*cfgPaths, *dsn, stderr)
	if err != nil {
		return fail(stderr, "%v", err)
	}
	opt := sqlmem.NamesOptions{ForceStale: *forceStale, Version: version}
	ctx := context.Background()
	var rep *sqlmem.NamesReport
	if verb == "new-installation" {
		rep, err = sqlmem.NewInstallation(ctx, resolved, opt)
	} else {
		rep, err = sqlmem.MigrateNames(ctx, resolved, down, opt)
	}
	if rep != nil {
		printNamesReport(stdout, rep)
	}
	if err != nil {
		return fail(stderr, "sqlmem %s: %v", verb, err)
	}
	if len(rep.Skipped) > 0 {
		fmt.Fprintf(stderr, "loomcycle: %d scope(s) were skipped and keep their old names and data; resolve them, then run the command again\n", len(rep.Skipped))
		return 3
	}
	return 0
}

// printNamesReport prints what a rename command did. Names and scope keys
// only; never a password or the DSN.
func printNamesReport(w io.Writer, r *sqlmem.NamesReport) {
	if r.Nothing {
		fmt.Fprintf(w, "nothing to do: the database already uses names version %d\n", r.ToVersion)
	}
	for _, m := range r.StaleCleared {
		fmt.Fprintf(w, "cleared stale server marker: %s\n", m)
	}
	if r.Nothing {
		return
	}
	fmt.Fprintf(w, "names version %d -> %d\n", r.FromVersion, r.ToVersion)
	for _, s := range r.Moved {
		fmt.Fprintf(w, "moved    %s/%s/%s: %s -> %s\n", s.Tenant, s.Scope, s.ScopeID, s.From, s.To)
	}
	if r.AlreadyDone > 0 {
		fmt.Fprintf(w, "already under the new names: %d scope(s)\n", r.AlreadyDone)
	}
	for _, s := range r.Skipped {
		fmt.Fprintf(w, "SKIPPED  %s/%s/%s (%s): %s\n", s.Tenant, s.Scope, s.ScopeID, s.From, s.Reason)
		if s.FinishSQL != "" {
			fmt.Fprintf(w, "%s", s.FinishSQL)
		}
	}
	if r.Unfinished {
		fmt.Fprintln(w, "new-installation is NOT finished: the database keeps its old id and servers will not start until every skipped scope is finished with the SQL above and the command is run again")
	}
	if len(r.Unregistered) > 0 {
		fmt.Fprintf(w, "not in the scope registry, left as they are (a run scope left by a stopped server, or a scope from before the registry): %s\n",
			strings.Join(r.Unregistered, ", "))
	}
}

// loadSqlmemDSN resolves the SQL Memory DSN: --dsn, then the config stack,
// then LOOMCYCLE_SQLMEM_PG_DSN. It says where the DSN came from, never the DSN.
func loadSqlmemDSN(cfgPaths []string, explicit string, stderr io.Writer) (string, error) {
	const from = "sqlmem: SQL Memory DSN taken from: %s\n"
	if explicit != "" {
		fmt.Fprintf(stderr, from, "--dsn")
		return explicit, nil
	}
	if len(cfgPaths) > 0 {
		stack, err := AssembleConfigStackForOfflineTool(nil, cfgPaths)
		if err != nil {
			return "", fmt.Errorf("config: %w", err)
		}
		cfg, err := LoadConfigForOfflineTool(stack, stderr)
		if err != nil {
			return "", fmt.Errorf("config: %w", err)
		}
		if cfg.Storage.SqlMemPgDSN == "" {
			return "", fmt.Errorf("no layer read (%s) gives storage.sqlmem_pg_dsn and LOOMCYCLE_SQLMEM_PG_DSN is unset", describeStack(stack))
		}
		fmt.Fprintf(stderr, from, "the config layers ("+describeStack(stack)+") or LOOMCYCLE_SQLMEM_PG_DSN")
		return cfg.Storage.SqlMemPgDSN, nil
	}
	if v := strings.TrimSpace(os.Getenv("LOOMCYCLE_SQLMEM_PG_DSN")); v != "" {
		fmt.Fprintf(stderr, from, "the environment (LOOMCYCLE_SQLMEM_PG_DSN)")
		return v, nil
	}
	return "", fmt.Errorf("no DSN: pass --dsn, --config <yaml>, or set LOOMCYCLE_SQLMEM_PG_DSN")
}
