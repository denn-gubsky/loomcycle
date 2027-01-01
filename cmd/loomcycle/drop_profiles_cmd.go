package main

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/denn-gubsky/loomcycle/internal/cli"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

const dropEmptyProfilesUsage = `Usage: loomcycle sqlmem drop-empty-profiles [--apply] [--force-stale] [--config <yaml>]... [--preset <name>]...

Drops the SQL Memory scope of every user whose scope holds only a User Profile
nobody has edited. Servers before this version wrote one for each new user; the
profile reads the same without it. A scope with any other document or table, or
with a profile that was changed in any way, is kept.

Without --apply it only lists them. Postgres only; run it with EVERY loomcycle
server stopped, with the server's own config and environment. It can be run again
after an interruption. Back up both databases first: a dropped scope cannot be
brought back.

An agent with ` + "`memory_roots: force`" + ` writes the profile again at its user's next run.
`

// runDropEmptyProfiles is `loomcycle sqlmem drop-empty-profiles` (RFC JM §2). It
// needs the main store, which holds the profiles' text, beside SQL Memory, so it
// opens both as the server does. Exit codes: 0 done, 1 a failure, 2 usage or
// configuration.
func runDropEmptyProfiles(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sqlmem drop-empty-profiles", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cfgPaths, presets []string
	fs.Func("config", "path to config YAML, as the server is given it (repeatable; default: the server's auto-discovery)", func(v string) error {
		cfgPaths = append(cfgPaths, v)
		return nil
	})
	fs.Func("preset", "embedded preset/bundle, as the server is given it (repeatable; default: LOOMCYCLE_PRESETS)", func(v string) error {
		presets = append(presets, v)
		return nil
	})
	apply := fs.Bool("apply", false, "drop them (default: only list them)")
	forceStale := fs.Bool("force-stale", false, "clear live-server markers older than a minute (servers that crashed) instead of refusing")
	fs.Usage = func() {
		fmt.Fprint(stderr, dropEmptyProfilesUsage+"\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	refuse := func(code int, format string, a ...any) int {
		fmt.Fprintf(stderr, "loomcycle: error: "+format+"\n", a...)
		return code
	}
	if fs.NArg() > 0 {
		return refuse(2, "unexpected argument %q", fs.Arg(0))
	}
	stack, err := cli.AssembleConfigStackForOfflineTool(presets, cfgPaths)
	if err != nil {
		return refuse(2, "%v", err)
	}
	cfg, err := cli.LoadConfigForOfflineTool(stack, stderr)
	if err != nil {
		return refuse(2, "config: %v", err)
	}
	if cfg.Storage.Backend != "postgres" || cfg.Storage.SqlMemPgDSN == "" {
		return refuse(2, "this command is for Postgres SQL Memory: the config must select the postgres backend and give storage.sqlmem_pg_dsn (or LOOMCYCLE_SQLMEM_PG_DSN)")
	}
	ctx := context.Background()
	cleared, err := sqlmem.CheckServersStopped(ctx, cfg.Storage.SqlMemPgDSN, sqlmem.NamesOptions{ForceStale: *forceStale})
	if err != nil {
		return refuse(1, "%v", err)
	}
	for _, m := range cleared {
		fmt.Fprintf(stdout, "cleared stale server marker: %s\n", m)
	}
	st, closeStore, err := openStore(cfg, false)
	if err != nil {
		return refuse(1, "store: %v", err)
	}
	defer closeStore()
	mgr, err := sqlmem.NewPostgres(ctx, dropProfilesSQLMemConfig(cfg))
	if err != nil {
		return refuse(1, "%v", err)
	}
	defer func() { _ = mgr.Close() }()
	if err := dropEmptyProfiles(ctx, st, mgr, *apply, stdout); err != nil {
		return refuse(1, "%v", err)
	}
	return 0
}

// dropProfilesSQLMemConfig leaves out the idle-scope and total-size limits: this
// command drops what it says it drops, and collects nothing else.
func dropProfilesSQLMemConfig(cfg *config.Config) sqlmem.Config {
	return sqlmem.Config{
		Version:             buildVersion,
		PgDSN:               cfg.Storage.SqlMemPgDSN,
		MaxScopePools:       cfg.Storage.SqlMemMaxScopePools,
		MaxConnections:      cfg.Storage.SqlMemMaxConnections,
		ConnectionsPerScope: cfg.Storage.SqlMemConnectionsPerScope,
		StatementTimeoutMS:  cfg.Storage.SqlMemStatementTimeoutMS,
		SharedSchemas:       cfg.Storage.SqlMemSharedSchemas,
	}
}

func dropEmptyProfiles(ctx context.Context, st store.Store, mgr *sqlmem.Manager, apply bool, out io.Writer) error {
	keys, err := mgr.ListScopes(ctx)
	if err != nil {
		return err
	}
	doc := &builtin.Document{Store: st, SqlMem: mgr}
	verb := "would drop"
	if apply {
		verb = "dropped"
	}
	users, dropped, failed := 0, 0, 0
	for _, key := range keys {
		if key.Scope != string(store.MemoryScopeUser) {
			continue
		}
		users++
		kept, err := doc.DropUneditedProfile(ctx, key, apply)
		switch {
		case err != nil:
			// One broken scope must not keep the rest; the exit code says so.
			failed++
			fmt.Fprintf(out, "FAILED  %s/%s: %v\n", key.Tenant, key.ScopeID, err)
		case kept != "":
			fmt.Fprintf(out, "kept  %s/%s: %s\n", key.Tenant, key.ScopeID, kept)
		default:
			dropped++
			fmt.Fprintf(out, "%s  %s/%s\n", verb, key.Tenant, key.ScopeID)
		}
	}
	fmt.Fprintf(out, "%d user scope(s): %s %d, kept %d, failed %d\n", users, verb, dropped, users-dropped-failed, failed)
	if !apply && dropped > 0 {
		fmt.Fprintln(out, "nothing was dropped; run again with --apply to drop them")
	}
	if failed > 0 {
		return fmt.Errorf("%d scope(s) could not be checked or dropped; run the command again", failed)
	}
	return nil
}
