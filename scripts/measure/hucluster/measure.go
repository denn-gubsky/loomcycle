package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Roles of the three lenses in a seed.
const (
	roleA   = "A"
	roleB   = "B"
	roleExc = "excluding"
)

// runRecord is one op=cluster call: what was asked, the answer (raw and the
// part read), or why it failed.
type runRecord struct {
	Role    string          `json:"role"`
	Lens    string          `json:"lens"`
	Seed    int64           `json:"seed"`
	Name    string          `json:"name"`
	Request map[string]any  `json:"request"`
	Raw     json.RawMessage `json:"answer,omitempty"`
	Error   string          `json:"error,omitempty"`
	Answer  *clusterAnswer  `json:"-"`
}

// result is everything the run writes.
type result struct {
	Stamp    string          `json:"stamp"`
	BaseURL  string          `json:"base_url"`
	Tenant   string          `json:"tenant,omitempty"`
	Scheme   string          `json:"scheme"`
	LensA    string          `json:"lens_a"`
	LensB    string          `json:"lens_b"`
	LensExc  string          `json:"lens_excluding"`
	Seeds    []int64         `json:"seeds"`
	Levels   int             `json:"levels"`
	Projects []string        `json:"projects,omitempty"`
	DryRun   bool            `json:"dry_run"`
	Compute  json.RawMessage `json:"compute,omitempty"`
	// ComputeError is why the node_stats compute failed; the clustering still
	// ran, against whatever bases were already fitted.
	ComputeError string       `json:"compute_error,omitempty"`
	Runs         []*runRecord `json:"runs"`
	Verdicts     []verdict    `json:"verdicts"`
	// Failed: a call failed, so the exit code is non-zero.
	Failed bool `json:"failed"`
}

func (r *result) baseName() string { return "hucluster-" + r.Stamp }

// measure runs the optional compute, then per seed A, B (compared with A's
// draft of the same seed) and the excluding lens, and evaluates each seed.
// Progress goes to log; nothing there names the bearer.
func measure(ctx context.Context, c *client, cfg *config, log io.Writer) *result {
	res := &result{
		Stamp: cfg.stampTime.Format("20060102-150405"), BaseURL: cfg.baseURL, Tenant: cfg.tenant,
		Scheme: cfg.scheme, LensA: cfg.lensA, LensB: cfg.lensB, LensExc: cfg.lensExc,
		Seeds: cfg.seeds, Levels: cfg.levels, Projects: cfg.projects, DryRun: cfg.dryRun,
	}
	if cfg.compute {
		fmt.Fprintln(log, "node_stats mode=compute…")
		raw, err := c.document(ctx, map[string]any{"op": "node_stats", "scope": "tenant", "mode": "compute"})
		if err != nil {
			res.ComputeError = err.Error()
			res.Failed = true
			fmt.Fprintln(log, "compute failed:", err)
		} else {
			res.Compute = raw
		}
	}
	for _, seed := range cfg.seeds {
		s := seedRuns{Seed: seed}
		s.A = clusterOnce(ctx, c, cfg, roleA, cfg.lensA, seed, nil, log)
		var compare []string
		if s.A.Answer != nil && s.A.Answer.Draft != nil {
			compare = []string{s.A.Answer.Draft.Path}
		}
		s.B = clusterOnce(ctx, c, cfg, roleB, cfg.lensB, seed, compare, log)
		s.Exc = clusterOnce(ctx, c, cfg, roleExc, cfg.lensExc, seed, nil, log)
		for _, r := range []*runRecord{s.A, s.B, s.Exc} {
			res.Runs = append(res.Runs, r)
			if r.Error != "" {
				res.Failed = true
			}
		}
		res.Verdicts = append(res.Verdicts, evaluate(s, cfg.scheme)...)
	}
	return res
}

// draftName is the draft's name: one Path segment, not starting with a dot.
func draftName(lens string, seed int64, stamp string) string {
	return fmt.Sprintf("hu-%s-s%d-%s", lens, seed, stamp)
}

func clusterOnce(ctx context.Context, c *client, cfg *config, role, lens string, seed int64, compare []string, log io.Writer) *runRecord {
	stamp := cfg.stampTime.Format("20060102-150405")
	r := &runRecord{Role: role, Lens: lens, Seed: seed, Name: draftName(lens, seed, stamp)}
	r.Request = map[string]any{
		"op": "cluster", "scope": "tenant", "lens": lens, "levels": cfg.levels,
		"seed": seed, "dry_run": cfg.dryRun,
	}
	if !cfg.dryRun {
		r.Request["name"] = r.Name
	}
	if len(cfg.projects) > 0 {
		r.Request["projects"] = cfg.projects
	}
	if len(compare) > 0 {
		r.Request["compare_drafts"] = compare
	}
	fmt.Fprintf(log, "cluster %s=%s seed %d…\n", role, lens, seed)
	raw, err := c.document(ctx, r.Request)
	if err != nil {
		r.Error = err.Error()
		fmt.Fprintln(log, "  failed:", err)
		return r
	}
	r.Raw = raw
	ans, err := decode[clusterAnswer](raw)
	if err != nil {
		r.Error = "decode answer: " + err.Error()
		return r
	}
	r.Answer = ans
	return r
}

// checkSetup reports whether each lens is declared in the tenant ontology and
// in force, and whether the excluding lens excludes the scheme. It only reads
// (describe_ontology): declaring a lens is an edit of the tenant ontology the
// operator makes by hand.
func checkSetup(ctx context.Context, c *client, cfg *config, out io.Writer) error {
	raw, err := c.document(ctx, map[string]any{"op": "describe_ontology", "scope": "tenant"})
	if err != nil {
		return err
	}
	ont, err := decode[ontologyAnswer](raw)
	if err != nil {
		return fmt.Errorf("decode describe_ontology: %w", err)
	}
	fmt.Fprintf(out, "ontology: exists %t, status %q, confirmed %t, %d lenses\n",
		ont.Exists, ont.Status, ont.Confirmed, len(ont.Lenses))
	ready := ont.Confirmed
	for _, want := range []struct{ role, name string }{{roleA, cfg.lensA}, {roleB, cfg.lensB}, {roleExc, cfg.lensExc}} {
		l := findLens(ont.Lenses, want.name)
		msg, ok := lensReadiness(l, want.role, cfg.scheme)
		ready = ready && ok
		fmt.Fprintf(out, "%s=%s: %s\n", want.role, want.name, msg)
	}
	if ready {
		fmt.Fprintln(out, "ready: run with -compute so the subspace bases are fitted")
	} else {
		fmt.Fprintln(out, "not ready: declare the lenses in the ontology's Lenses section and confirm it (see README.md)")
	}
	return nil
}

func findLens(ls []lensEntry, name string) *lensEntry {
	for i := range ls {
		if strings.EqualFold(ls[i].Name, name) {
			return &ls[i]
		}
	}
	return nil
}

// lensReadiness says what is missing for l to serve as role.
func lensReadiness(l *lensEntry, role, scheme string) (string, bool) {
	switch {
	case l == nil:
		return "not declared", false
	case l.EntryStatus == "retired":
		return "retired", false
	case !l.InForce:
		return "declared but not in force: " + strings.Join(l.Issues, "; "), false
	case l.Kind != "subspace":
		return fmt.Sprintf("kind %q, want subspace", l.Kind), false
	case role == roleExc && !strings.EqualFold(l.Excluding, scheme):
		return fmt.Sprintf("excludes %q, want @excluding %s", l.Excluding, scheme), false
	}
	return fmt.Sprintf("in force, subspace, %d anchors", len(l.Anchors)), true
}
