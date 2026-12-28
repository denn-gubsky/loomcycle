package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"

	"github.com/denn-gubsky/loomcycle/internal/keyrotation"
)

const secretsResealUsage = "Usage: loomcycle secrets reseal [--server-key <key id>] [--json] [--config <yaml>]... [--preset <name>]..."

// runSecretsReseal is `loomcycle secrets reseal` (RFC JE §4.2). It is a dry
// run unless --server-key names this process's own current key: sealing rows
// under a key the running server does not have would lock it out of them, so
// the operator copies the id from the server, not from here.
func runSecretsReseal(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("secrets reseal", flag.ContinueOnError)
	open := secretsStoreFlags(fs)
	serverKey := fs.String("server-key", "", "write the changes; the current key's id as the running server gives it (its boot log, or GET /v1/_secrets/status)")
	asJSON := fs.Bool("json", false, "print one JSON object")
	usage := func() {
		fmt.Fprintln(stderr, secretsResealUsage)
		fmt.Fprintln(stderr)
		fmt.Fprintln(stderr, "Seals stored secrets (credentials, authenticator secrets, OIDC signing keys, secrets")
		fmt.Fprintln(stderr, "of queued runs) again under LOOMCYCLE_SECRET_KEY, so that they no longer need")
		fmt.Fprintln(stderr, "LOOMCYCLE_SECRET_KEY_PREVIOUS. Without --server-key it writes nothing and says what it")
		fmt.Fprintln(stderr, "would do. Run it with the server's own config and environment, after every replica")
		fmt.Fprintln(stderr, "has restarted with both keys. It is safe while servers run, and safe to stop and run")
		fmt.Fprintln(stderr, "again. It does not move tokens, passwords, recovery codes or the audit chain; see")
		fmt.Fprintln(stderr, "`loomcycle secrets status`. It prints key ids and counts, never a key, and a name only")
		fmt.Fprintln(stderr, "for a Crypto key with a version that does not open.")
		fmt.Fprintln(stderr)
		fs.SetOutput(stderr)
		fs.PrintDefaults()
	}
	if !parseSecretsArgs(fs, args, secretsResealUsage, usage, stderr) {
		return 2
	}
	write := false
	fs.Visit(func(f *flag.Flag) { write = write || f.Name == "server-key" })
	db, code := open(stderr)
	if code != 0 {
		return code
	}
	defer db.close()

	// --server-key "" (an unset shell variable) is a wrong key, not a dry run.
	if write && *serverKey != db.keys.CurrentID() {
		// The value is not repeated: someone may have pasted the key itself.
		// Nor is the right id given: copied from here it would pass, and
		// prove nothing about the server.
		fmt.Fprintln(stderr, "loomcycle: refused: --server-key is not the id of this command's current key. Nothing was changed.\n"+
			"Copy current_key from the running server's boot log or status route, and run this with that server's environment.")
		return 2
	}
	ctx := context.Background()
	before, err := keyrotation.Survey(ctx, db.store, db.keys, false)
	if err != nil {
		fmt.Fprintf(stderr, "loomcycle: error: reading the stores: %v\n", err)
		return 1
	}
	if why := resealRefusal(before); why != "" {
		fmt.Fprintf(stderr, "loomcycle: refused: %s Nothing was changed.\n", why)
		return 2
	}
	done, resealErr := keyrotation.Reseal(ctx, db.store, db.keys, write)
	if resealErr != nil {
		fmt.Fprintf(stderr, "loomcycle: error: %v\nWhat was moved before this stays moved. Run the command again to go on.\n", resealErr)
	}
	after, err := keyrotation.Survey(ctx, db.store, db.keys, true)
	if err != nil {
		fmt.Fprintf(stderr, "loomcycle: error: reading the stores: %v\n", err)
		return 1
	}
	if *asJSON {
		b, _ := json.Marshal(struct {
			DryRun bool                   `json:"dry_run"`
			Reseal []keyrotation.Resealed `json:"reseal"`
			Status keyrotation.Status     `json:"status"`
		}{!write, done, after})
		fmt.Fprintln(stdout, string(b))
	} else {
		printResealed(stdout, done, write, after.CurrentKey)
		printSecretsStatus(stdout, after, nil, false)
	}
	switch {
	case resealErr != nil:
		return 1
	case write && after.SealedRows(keyrotation.ClassPrevious) > 0:
		return 1
	}
	for _, r := range done {
		if r.Unopened > 0 {
			return 1
		}
	}
	return 0
}

// resealRefusal says why these keys cannot be the server's, or "".
func resealRefusal(s keyrotation.Status) string {
	other := s.SealedRows(keyrotation.ClassOther)
	switch {
	case other == 0:
		return ""
	case s.PreviousKey == "":
		return fmt.Sprintf("%d sealed rows are under another key and LOOMCYCLE_SECRET_KEY_PREVIOUS is not set. Set it to the key they are under.", other)
	case s.SealedRows(keyrotation.ClassCurrent)+s.SealedRows(keyrotation.ClassPrevious) == 0:
		return fmt.Sprintf("all %d sealed rows are under a key that is neither LOOMCYCLE_SECRET_KEY nor LOOMCYCLE_SECRET_KEY_PREVIOUS. Check that both are the server's.", other)
	}
	return ""
}

func printResealed(w io.Writer, done []keyrotation.Resealed, write bool, current string) {
	verb := "moved to key " + current
	if !write {
		verb = "would move to key " + current
		fmt.Fprintln(w, "Dry run: nothing is written.")
	}
	var unopened, busy int64
	for _, r := range done {
		fmt.Fprintf(w, "%s: %d %s", r.Store, r.Moved, verb)
		if r.Unopened > 0 {
			fmt.Fprintf(w, ", %d do not open", r.Unopened)
		}
		if r.Busy > 0 {
			fmt.Fprintf(w, ", %d in use", r.Busy)
		}
		fmt.Fprintln(w)
		unopened += r.Unopened
		busy += r.Busy
	}
	inUse, retired := map[string]bool{}, 0
	for _, r := range done {
		for _, v := range r.Versions {
			state := "in use"
			if v.Retired {
				state = "retired"
				retired++
			} else {
				inUse[fmt.Sprintf("%q %q %q %q", v.Tenant, v.Scope, v.ScopeID, v.Name)] = true
			}
			fmt.Fprintf(w, "Crypto key %q (tenant %q, scope %q %q): version %d does not open (%s)\n", v.Name, v.Tenant, v.Scope, v.ScopeID, v.Version, state)
		}
	}
	if len(inUse) > 0 {
		fmt.Fprintln(w, "A Crypto key with a version in use that does not open does not work now. Do not delete the key: its other\n"+
			"versions are kept and may be all that can decrypt older data. Restore it from a backup, or retire the bad\n"+
			"version and every one below it for good (CredentialDef op=set_min_version, one above the bad version).")
	}
	if retired > 0 {
		fmt.Fprintln(w, "A retired version is used by nothing, so one that does not open keeps no key needed. Remove it when you like\n"+
			"(CredentialDef op=delete_version). It is no reason to delete the key.")
	}
	if unopened > 0 {
		fmt.Fprintln(w, "A row that does not open holds a value that names the previous key but is damaged, or was copied from another\n"+
			"row. That value is left as it is and does not work now either. If it is not one of the Crypto keys named above,\n"+
			"set it again.")
	}
	if busy > 0 {
		fmt.Fprintln(w, "A row in use changed while this ran, or is an OAuth credential being refreshed or connected. Run the command\n"+
			"again in a minute.")
	}
	if !write {
		fmt.Fprintln(w, "To write, run it again with --server-key <key id>, where the id is the current_key in the running server's boot")
		fmt.Fprintln(w, "log or in GET /v1/_secrets/status. Every replica must have restarted with both keys first.")
	}
	fmt.Fprintln(w)
}
