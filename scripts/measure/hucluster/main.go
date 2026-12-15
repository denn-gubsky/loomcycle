// Command hucluster is the RFC HU P5 measurement: it calls Document op=cluster
// on a running loomcycle over POST /v1/_document for two subspace lenses and
// one lens that excludes the topics scheme, at two seeds, and judges the
// answers against the plan's exit criteria. It is a standalone program; the
// runtime does not import it. See README.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, os.Getenv, time.Now))
}

// config is the parsed command line.
type config struct {
	baseURL   string
	tokenEnv  string
	tenant    string
	lensA     string
	lensB     string
	lensExc   string
	scheme    string
	seeds     []int64
	levels    int
	projects  []string
	out       string
	dryRun    bool
	setup     bool
	compute   bool
	timeout   time.Duration
	stampTime time.Time
}

// run returns the exit code: 0 when the measurement was taken (a failed
// criterion included), 1 on a call that failed, 2 on a usage error.
func run(args []string, stdout, stderr io.Writer, getenv func(string) string, now func() time.Time) int {
	cfg, err := parseFlags(args, stderr)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(stderr, "hucluster:", err)
		}
		return 2
	}
	cfg.stampTime = now().UTC()
	token := getenv(cfg.tokenEnv)
	if token == "" {
		fmt.Fprintf(stderr, "hucluster: $%s is empty; export the bearer under that name\n", cfg.tokenEnv)
		return 2
	}
	c := &client{base: cfg.baseURL, tenant: cfg.tenant, token: token, http: &http.Client{Timeout: cfg.timeout}}
	ctx := context.Background()

	if cfg.setup {
		if err := checkSetup(ctx, c, cfg, stdout); err != nil {
			fmt.Fprintln(stderr, "hucluster:", err)
			return 1
		}
		return 0
	}
	res := measure(ctx, c, cfg, stderr)
	if err := write(cfg.out, res); err != nil {
		fmt.Fprintln(stderr, "hucluster:", err)
		return 1
	}
	fmt.Fprintf(stderr, "wrote %s and .md\n", filepath.Join(cfg.out, res.baseName()+".json"))
	for _, v := range res.Verdicts {
		fmt.Fprintf(stdout, "seed %d %s: %s\n", v.Seed, v.Criterion, v.Status)
	}
	if res.Failed {
		return 1
	}
	return 0
}

func parseFlags(args []string, stderr io.Writer) (*config, error) {
	fs := flag.NewFlagSet("hucluster", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := &config{}
	var seeds, projects string
	fs.StringVar(&cfg.baseURL, "base-url", "http://127.0.0.1:8787", "loomcycle base URL")
	fs.StringVar(&cfg.tokenEnv, "token-env", "LOOMCYCLE_TOKEN", "NAME of the environment variable holding the bearer (its value is never printed)")
	fs.StringVar(&cfg.tenant, "tenant", "", "?tenant= focus for an admin bearer; empty for a tenant operator's own")
	fs.StringVar(&cfg.lensA, "lens-a", "", "first subspace lens (required)")
	fs.StringVar(&cfg.lensB, "lens-b", "", "second subspace lens, compared with A's draft (required)")
	fs.StringVar(&cfg.lensExc, "lens-excluding", "", "the lens declared @excluding the scheme (required)")
	fs.StringVar(&cfg.scheme, "scheme", "topics", "scheme the agreement criteria read")
	fs.StringVar(&seeds, "seeds", "1,2", "comma-separated seeds")
	fs.IntVar(&cfg.levels, "levels", 1, "cluster tree depth, 1 to 3")
	fs.StringVar(&projects, "projects", "", "comma-separated classes whose documents are clustered; empty for all")
	fs.StringVar(&cfg.out, "out", "", "output directory, outside any git checkout (required unless -setup)")
	fs.BoolVar(&cfg.dryRun, "dry-run", false, "pass dry_run: true (no drafts written; the A-vs-B criterion is then not evaluable)")
	fs.BoolVar(&cfg.setup, "setup", false, "only report whether the three lenses are declared and in force; writes nothing")
	fs.BoolVar(&cfg.compute, "compute", false, "first run node_stats mode=compute (no scheme) so subspace bases are fitted")
	fs.DurationVar(&cfg.timeout, "timeout", 15*time.Minute, "per-call HTTP timeout")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if cfg.lensA == "" || cfg.lensB == "" || cfg.lensExc == "" {
		return nil, errors.New("need -lens-a, -lens-b and -lens-excluding")
	}
	if cfg.lensA == cfg.lensB {
		return nil, errors.New("-lens-a and -lens-b must differ")
	}
	if cfg.levels < 1 || cfg.levels > 3 {
		return nil, errors.New("-levels must be 1 to 3")
	}
	var err error
	if cfg.seeds, err = parseSeeds(seeds); err != nil {
		return nil, fmt.Errorf("-seeds: %w", err)
	}
	for _, p := range strings.Split(projects, ",") {
		if p = strings.TrimSpace(p); p != "" {
			cfg.projects = append(cfg.projects, p)
		}
	}
	if cfg.setup {
		return cfg, nil
	}
	if cfg.out == "" {
		return nil, errors.New("need -out <directory outside the repo>")
	}
	if err := refuseInsideCheckout(cfg.out); err != nil {
		return nil, err
	}
	return cfg, nil
}

func parseSeeds(s string) ([]int64, error) {
	var out []int64
	seen := map[int64]bool{}
	for _, p := range strings.Split(s, ",") {
		n, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil {
			return nil, err
		}
		if seen[n] {
			return nil, fmt.Errorf("seed %d twice", n)
		}
		seen[n] = true
		out = append(out, n)
	}
	return out, nil
}

// refuseInsideCheckout refuses an output directory in a git checkout (a
// directory with .git, file or directory, at or above it): the output names
// documents and quotes their briefs, and must not be committed by accident.
func refuseInsideCheckout(out string) error {
	abs, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return fmt.Errorf("-out %s is inside the git checkout at %s; write the results outside it", out, d)
		}
		if filepath.Dir(d) == d {
			return nil
		}
	}
}

// write keeps the results private to the operator (0700 / 0600): they hold
// document titles and briefs of the measured tenant.
func write(dir string, res *result) error {
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	j, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return err
	}
	base := filepath.Join(dir, res.baseName())
	// #nosec G703 -- the operator names the output directory on the command line
	if err := os.WriteFile(base+".json", j, 0o600); err != nil {
		return err
	}
	// #nosec G703 -- the operator names the output directory on the command line
	return os.WriteFile(base+".md", []byte(render(res)), 0o600)
}
