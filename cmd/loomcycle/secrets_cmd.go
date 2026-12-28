package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/denn-gubsky/loomcycle/internal/cli"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/keyrotation"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// logSecretKeyRotation names both master keys at boot while a previous one is
// set, so an operator can compare replicas and is told where to see what
// still needs it. The ids are not secret (credential.KeyID). Both keys were
// parsed by the caller; one that does not parse stopped the boot there.
func logSecretKeyRotation(current, previous string) {
	cur, _ := credential.KeyID(current)
	prev, _ := credential.KeyID(previous)
	switch {
	case cur == "" || prev == "":
	case cur == prev:
		slog.Warn("secrets: LOOMCYCLE_SECRET_KEY_PREVIOUS is the same key as LOOMCYCLE_SECRET_KEY, so it is not used; remove it", "key", cur)
	default:
		slog.Info("secrets: a previous LOOMCYCLE_SECRET_KEY is set; run `loomcycle secrets status` to see what still needs it before you remove it",
			"current_key", cur, "previous_key", prev)
	}
}

// runSecrets is `loomcycle secrets <verb>` (RFC JE). It lives here and not in
// internal/cli because it opens the store exactly as the server does, like
// runTokens. Exit codes: 0 ok, 1 an operational failure (or, with --check, a
// previous key still needed), 2 a usage or configuration error or a refusal.
func runSecrets(args []string, stdout, stderr io.Writer) int {
	verb := ""
	if len(args) > 0 {
		verb = args[0]
	}
	switch verb {
	case "status":
		return runSecretsStatus(args[1:], stdout, stderr)
	case "reseal":
		return runSecretsReseal(args[1:], stdout, stderr)
	}
	fmt.Fprintln(stderr, secretsStatusUsage)
	fmt.Fprintln(stderr, secretsResealUsage)
	return 2
}

const secretsStatusUsage = "Usage: loomcycle secrets status [--list] [--check] [--json] [--config <yaml>]... [--preset <name>]..."

func runSecretsStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("secrets status", flag.ContinueOnError)
	open := secretsStoreFlags(fs)
	list := fs.Bool("list", false, "also name each token, and the tenant and subject of each password and set of recovery codes, that still needs the previous key")
	check := fs.Bool("check", false, "exit 1 while anything still needs the previous key")
	asJSON := fs.Bool("json", false, "print one JSON object")
	usage := func() {
		fmt.Fprintln(stderr, secretsStatusUsage)
		fmt.Fprintln(stderr)
		fmt.Fprintln(stderr, "Counts, per store, the rows under LOOMCYCLE_SECRET_KEY and under")
		fmt.Fprintln(stderr, "LOOMCYCLE_SECRET_KEY_PREVIOUS, and says what still needs the previous key. Run it")
		fmt.Fprintln(stderr, "with the server's own config and environment. It writes no data (opening the store")
		fmt.Fprintln(stderr, "applies its schema, as the server does), opens no sealed value and prints key ids,")
		fmt.Fprintln(stderr, "never a key. It reads every audit row. Safe while servers are running.")
		fmt.Fprintln(stderr)
		fs.SetOutput(stderr)
		fs.PrintDefaults()
	}
	if !parseSecretsArgs(fs, args, secretsStatusUsage, usage, stderr) {
		return 2
	}
	db, code := open(stderr)
	if code != 0 {
		return code
	}
	defer db.close()

	ctx := context.Background()
	st, err := keyrotation.Survey(ctx, db.store, db.keys, true)
	if err != nil {
		fmt.Fprintf(stderr, "loomcycle: error: reading the stores: %v\n", err)
		return 1
	}
	var left []keyrotation.Left
	if *list {
		if left, err = keyrotation.ListLeft(ctx, db.store, db.keys); err != nil {
			fmt.Fprintf(stderr, "loomcycle: error: reading the stores: %v\n", err)
			return 1
		}
	}
	if *asJSON {
		b, _ := json.Marshal(struct {
			keyrotation.Status
			AuditOverlapRows int64              `json:"audit_overlap_rows,omitempty"`
			Left             []keyrotation.Left `json:"left,omitempty"`
		}{st, st.Audit.Overlap, left})
		fmt.Fprintln(stdout, string(b))
	} else {
		printSecretsStatus(stdout, st, left, *list)
	}
	if *check && len(st.Needs) > 0 {
		return 1
	}
	return 0
}

// parseSecretsArgs parses a `secrets` command's arguments. These commands are
// about keys, so a key pasted in the wrong place is a likely mistake, and
// stderr often ends up in a log: nothing that was typed is repeated, not even
// by the flag package, whose errors quote it. help prints the whole help.
func parseSecretsArgs(fs *flag.FlagSet, args []string, usageLine string, help func(), stderr io.Writer) bool {
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	err := fs.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		help()
		return false
	case err != nil:
		fmt.Fprintln(stderr, "loomcycle: error: an unknown flag, or a flag without a valid value (not repeated here, in case it is a key)")
	case fs.NArg() > 0:
		fmt.Fprintln(stderr, "loomcycle: error: unexpected argument (not repeated here, in case it is a key)")
	default:
		return true
	}
	fmt.Fprintln(stderr, usageLine)
	return false
}

// secretsDB is the server's store and keys, opened for a `secrets` command.
type secretsDB struct {
	store store.Store
	keys  keyrotation.Keys
	close func()
}

// secretsStoreFlags adds --config and --preset and returns what opens the
// server's own database under its keys. A code other than 0 is the exit code,
// with the reason already printed.
func secretsStoreFlags(fs *flag.FlagSet) func(stderr io.Writer) (secretsDB, int) {
	var cfgPaths, presets []string
	fs.Func("config", "path to config YAML, as the server is given it (repeatable; default: the server's auto-discovery)", func(v string) error {
		cfgPaths = append(cfgPaths, v)
		return nil
	})
	fs.Func("preset", "embedded preset/bundle, as the server is given it (repeatable; default: LOOMCYCLE_PRESETS)", func(v string) error {
		presets = append(presets, v)
		return nil
	})
	return func(stderr io.Writer) (secretsDB, int) {
		fail := func(code int, format string, args ...any) (secretsDB, int) {
			fmt.Fprintf(stderr, "loomcycle: error: "+format+"\n", args...)
			return secretsDB{}, code
		}
		// The offline tool's assembly and load, as `tokens rewrap` and `audit
		// verify` use: a variable this command never reads cannot stop it.
		stack, err := cli.AssembleConfigStackForOfflineTool(presets, cfgPaths)
		if err != nil {
			return fail(2, "%v", err)
		}
		cfg, err := cli.LoadConfigForOfflineTool(stack, stderr)
		if err != nil {
			return fail(2, "config: %v", err)
		}
		keys, err := secretsKeys(cfg)
		if err != nil {
			return fail(2, "%v", err)
		}
		// A sqlite path that does not exist is not the server's database;
		// opening it would create an empty one that needs no key at all.
		if cfg.Storage.Backend == "sqlite" || cfg.Storage.Backend == "" {
			dbPath := filepath.Join(cfg.Env.DataDir, "loomcycle.db")
			if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
				return fail(2, "no database at %s: run with the server's LOOMCYCLE_DATA_DIR and config", dbPath)
			}
		}
		st, closeStore, err := openStore(cfg, false)
		if err != nil {
			return fail(1, "store: %v", err)
		}
		return secretsDB{store: st, keys: keys, close: closeStore}, 0
	}
}

func secretsKeys(cfg *config.Config) (keyrotation.Keys, error) {
	if strings.TrimSpace(cfg.Env.SecretKey) == "" {
		return keyrotation.Keys{}, errors.New("LOOMCYCLE_SECRET_KEY is not set: run with the server's environment")
	}
	h, err := cfg.Env.TokenHasher()
	if err != nil {
		return keyrotation.Keys{}, err
	}
	return keyrotation.NewKeys(cfg.Env.SecretKey, cfg.Env.SecretKeyPrevious, h)
}

// printSecretsStatus writes the report. Every text that comes from the
// database is quoted: a row could otherwise carry terminal escapes.
func printSecretsStatus(w io.Writer, st keyrotation.Status, left []keyrotation.Left, listed bool) {
	fmt.Fprintf(w, "current key:  %s\n", st.CurrentKey)
	if st.PreviousKey == "" {
		fmt.Fprintln(w, "previous key: not set")
	} else {
		fmt.Fprintf(w, "previous key: %s\n", st.PreviousKey)
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "store\tcurrent\tprevious\tunknown key\tnot recorded\t")
	for _, s := range st.Stores {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t\n", s.Store, s.Rows(keyrotation.ClassCurrent), s.Rows(keyrotation.ClassPrevious),
			s.Rows(keyrotation.ClassOther), s.Rows(keyrotation.ClassNotRecorded))
	}
	_ = tw.Flush()
	fmt.Fprintln(w)

	unknown := int64(0)
	for _, s := range st.Stores {
		for _, c := range s.Counts {
			if c.Key != keyrotation.ClassOther {
				continue
			}
			unknown += c.Rows
			if c.KeyID != "" {
				fmt.Fprintf(w, "%s: %d under the unknown key %s\n", s.Store, c.Rows, c.KeyID)
			}
		}
	}
	if unknown > 0 {
		fmt.Fprintln(w, "Rows under an unknown key do not open or verify now. If you have that key, set it as LOOMCYCLE_SECRET_KEY_PREVIOUS.")
		fmt.Fprintln(w)
	}

	if n := st.Retired.Previous + st.Retired.Other; n > 0 {
		fmt.Fprintf(w, "Crypto keys also hold %d retired versions under the previous key and %d under an unknown one. They are not in the\n"+
			"counts: nothing uses a retired version. `loomcycle secrets reseal` moves those that open. Without its key a version is\n"+
			"lost, and its Crypto key cannot be exported until that version is removed (CredentialDef op=delete_version).\n\n", st.Retired.Previous, st.Retired.Other)
	}
	switch {
	case len(st.Needs) > 0:
		fmt.Fprintln(w, "The previous key is still needed:")
	case st.PreviousKey == "":
		fmt.Fprintln(w, "No previous key is set, and nothing is counted against one.")
	default:
		fmt.Fprintln(w, "The previous key is no longer needed by this database.")
		fmt.Fprintln(w, "A backup taken before now may still need it: keep it offline for as long as you keep that backup.")
	}
	if slices.Contains(st.Needs, keyrotation.NeedReseal) {
		fmt.Fprintln(w, "- Sealed values are left. Run `loomcycle secrets reseal`.")
	}
	if slices.Contains(st.Needs, keyrotation.NeedPeople) {
		fmt.Fprintf(w, "- Tokens (%d), passwords (%d) and recovery codes (%d) are left. A token moves at its next use and a password\n"+
			"  at the next sign-in. Mint again, or reset, what is not used. A recovery code does not move: people make a new\n"+
			"  set. A code stored by an older release does not say which key it is under, so it counts while a previous key is set.\n",
			st.Store(keyrotation.StoreOperatorTokens).Rows(keyrotation.ClassPrevious),
			st.Store(keyrotation.StorePasswords).Rows(keyrotation.ClassPrevious),
			st.Store(keyrotation.StoreRecoveryCodes).Rows(keyrotation.ClassPrevious)+st.Store(keyrotation.StoreRecoveryCodes).Rows(keyrotation.ClassNotRecorded))
		if !listed {
			fmt.Fprintln(w, "  Run with --list to name them.")
		}
	}
	if slices.Contains(st.Needs, keyrotation.NeedAudit) {
		fmt.Fprintln(w, "- The audit chain still needs the previous key. This release cannot move the chain, so keep that key:")
		fmt.Fprintln(w, "  without it `loomcycle audit verify` reports a break and the retention prune refuses.")
	}
	if st.Audit.Overlap > 0 {
		fmt.Fprintf(w, "\n%d audit rows in %d chains are signed with the previous key after rows signed with the current one, so those\n"+
			"chains do not verify. Replicas restarted one by one for a key change leave such rows; so would someone who holds\n"+
			"the previous key. Run `loomcycle audit verify --all` to see where each chain breaks.\n", st.Audit.Overlap, st.Audit.OverlapChains)
	}
	if len(left) > 0 {
		fmt.Fprintln(w)
	}
	for _, l := range left {
		switch {
		case l.DefID != "":
			fmt.Fprintf(w, "%s: %q tenant %q subject %q\n", l.Store, l.DefID, l.Tenant, l.Subject)
		default:
			fmt.Fprintf(w, "%s: tenant %q subject %q (%d, %s)\n", l.Store, l.Tenant, l.Subject, l.Rows, l.Key)
		}
	}
}
