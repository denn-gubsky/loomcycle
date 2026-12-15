package main

import (
	"fmt"
	"strings"
)

// render writes the readable report. Every number in it is also in the JSON.
func render(r *result) string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	p("# RFC HU P5 measurement — Document op=cluster\n\n")
	p("Taken %s UTC against %s. Lenses: A `%s`, B `%s`, excluding `%s`; scheme `%s`; seeds %v; levels %d",
		r.Stamp, r.BaseURL, r.LensA, r.LensB, r.LensExc, r.Scheme, r.Seeds, r.Levels)
	if len(r.Projects) > 0 {
		p("; projects %s", strings.Join(r.Projects, ", "))
	}
	if r.DryRun {
		p("; dry run (no drafts written)")
	}
	p(".\n\n")
	renderCompute(p, r)
	renderRuns(p, r)
	renderVerdicts(p, r)
	return b.String()
}

func renderCompute(p printer, r *result) {
	if r.ComputeError != "" {
		p("## node_stats compute\n\nFailed: %s\n\n", r.ComputeError)
		return
	}
	if r.Compute == nil {
		return
	}
	p("## node_stats compute\n\n")
	ca, err := decode[computeAnswer](r.Compute)
	if err != nil || ca.Lenses == nil || len(ca.Lenses.Lenses) == 0 {
		p("No lens basis reported.")
		if ca != nil && ca.Note != "" {
			p(" %s", ca.Note)
		}
		p("\n\n")
		return
	}
	p("| lens | status | version | k | corpus | reason |\n|---|---|---:|---:|---:|---|\n")
	for _, l := range ca.Lenses.Lenses {
		p("| %s | %s | %d | %d | %d | %s |\n", l.Lens, l.Status, l.Version, l.K, l.CorpusN, l.Reason)
	}
	p("\n")
}

type printer func(format string, a ...any)

func renderRuns(p printer, r *result) {
	p("## Runs\n\n")
	p("ARI is the level-1 adjusted Rand index against `%s`; compare is B's index against A's draft of the same seed. ", r.Scheme)
	p("Silhouette is about 0.5 even on data with no structure: read it beside stability and coverage.\n\n")
	p("| lens | seed | corpus | clustered | routed | skipped | loose | k | silhouette | coverage | found | kept | ARI | compare | draft |\n")
	p("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|---|---:|---:|---|\n")
	var notes []string
	for _, run := range r.Runs {
		if run.Error != "" {
			p("| %s | %d | | | | | | | | | | | | | call failed |\n", label(run), run.Seed)
			notes = append(notes, fmt.Sprintf("%s seed %d: %s", label(run), run.Seed, run.Error))
			continue
		}
		a := run.Answer
		if a.Note != "" {
			notes = append(notes, fmt.Sprintf("%s seed %d: %s", label(run), run.Seed, a.Note))
		}
		if a.Truncated {
			notes = append(notes, fmt.Sprintf("%s seed %d: the time budget ended level 1; nothing clustered", label(run), run.Seed))
		}
		k, sil, cov, found, kept, ari, cmp := "", "", "", "", "", "", ""
		if o := a.Overall; o != nil {
			k, cov, found, kept = fmt.Sprint(o.K), fmt.Sprintf("%.1f%%", o.Coverage*100), ints(o.Found), ints(o.Kept)
			sil = optFloat(o.Silhouette)
			if ag := o.agreementWith(r.Scheme); ag != nil {
				ari = optFloat(ag.ARI)
			}
			if len(o.Compare) > 0 {
				cmp = optFloat(o.Compare[0].ARI)
			}
			if o.Truncated || o.LevelsCut > 0 {
				notes = append(notes, fmt.Sprintf("%s seed %d: deeper levels cut (truncated %t, levels_cut %d)",
					label(run), run.Seed, o.Truncated, o.LevelsCut))
			}
		}
		draft := ""
		if a.Draft != nil {
			draft = a.Draft.Path
		}
		p("| %s | %d | %d | %d | %d | %d | %d | %s | %s | %s | %s | %s | %s | %s | %s |\n",
			label(run), run.Seed, a.Corpus, a.Clustered, a.Routed, a.Skipped.total(), a.Loose,
			k, sil, cov, found, kept, ari, cmp, draft)
	}
	p("\n")
	if len(notes) > 0 {
		p("Notes:\n\n")
		for _, n := range notes {
			p("- %s\n", n)
		}
		p("\n")
	}
}

func renderVerdicts(p printer, r *result) {
	p("## Exit criteria\n\n")
	p("Fixed in advance; a failure is a finding, not a reason to change a threshold.\n\n")
	for _, v := range r.Verdicts {
		p("- seed %d, %s: **%s** — %s\n", v.Seed, v.Criterion, strings.ToUpper(v.Status), v.Detail)
	}
	p("\n")
}

func optFloat(f *float64) string {
	if f == nil {
		return "—"
	}
	return fmt.Sprintf("%.3f", *f)
}

func ints(xs []int) string {
	s := make([]string, len(xs))
	for i, x := range xs {
		s[i] = fmt.Sprint(x)
	}
	return strings.Join(s, "/")
}
