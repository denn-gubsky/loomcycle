package main

import (
	"fmt"
	"strings"
)

// The exit criteria of RFC HU P5 (plan PR4). They are fixed: a failed
// criterion is recorded as a finding, never passed by moving a constant.
const (
	// A subspace lens must cluster differently from the topics scheme...
	subspaceMaxARI = 0.3
	// ...while still placing most documents in a kept cluster.
	subspaceMinCoverage = 0.70
	// The two subspace lenses must cluster differently from each other...
	pairMaxARI = 0.3
	// ...with clusters that survive the stability judgement (level 1).
	pairMinKeptShare = 0.5
	// A lens that projects the topics scheme out must not rebuild it.
	excludingMaxARI = 0.2
)

// Verdict outcomes. notEvaluable is neither a pass nor a fail: the figure the
// criterion reads is missing (a refused call, no vectors, a dry run with no
// draft to compare, no document compared against the scheme).
const (
	pass         = "pass"
	fail         = "fail"
	notEvaluable = "not_evaluable"
)

// Criterion names, as they appear in the output.
const (
	critSubspace  = "subspace_lens_vs_scheme"
	critPair      = "lens_a_vs_lens_b"
	critExcluding = "excluding_lens_vs_scheme"
)

// verdict is one criterion at one seed.
type verdict struct {
	Criterion string `json:"criterion"`
	Seed      int64  `json:"seed"`
	Status    string `json:"status"`
	Detail    string `json:"detail"`
}

// seedRuns is the three calls of one seed. A nil answer is a call that failed.
type seedRuns struct {
	Seed      int64
	A, B, Exc *runRecord
}

// evaluate returns the three verdicts of one seed against scheme.
func evaluate(s seedRuns, scheme string) []verdict {
	return []verdict{
		evalSubspace(s, scheme),
		evalPair(s),
		evalExcluding(s, scheme),
	}
}

// evalSubspace passes when at least one of the two subspace lenses has an
// ARI against scheme under subspaceMaxARI and a coverage of at least
// subspaceMinCoverage ("a subspace lens" in the plan).
func evalSubspace(s seedRuns, scheme string) verdict {
	v := verdict{Criterion: critSubspace, Seed: s.Seed, Status: notEvaluable}
	var parts []string
	for _, r := range []*runRecord{s.A, s.B} {
		ari, why := schemeARI(r, scheme)
		if why != "" {
			parts = append(parts, fmt.Sprintf("%s: %s", label(r), why))
			continue
		}
		cov := r.Answer.Overall.Coverage
		ok := ari < subspaceMaxARI && cov >= subspaceMinCoverage
		parts = append(parts, fmt.Sprintf("%s: ARI %.3f, coverage %.1f%% (%s)", label(r), ari, cov*100, passFail(ok)))
		switch {
		case ok:
			v.Status = pass
		case v.Status == notEvaluable:
			v.Status = fail
		}
	}
	v.Detail = fmt.Sprintf("needs ARI vs %s < %.2f and coverage >= %.0f%% on one lens; %s",
		scheme, subspaceMaxARI, subspaceMinCoverage*100, strings.Join(parts, "; "))
	return v
}

// evalPair passes when B's comparison with A's draft has an ARI under
// pairMaxARI and both lenses kept at least pairMinKeptShare of the level-1
// clusters they found.
func evalPair(s seedRuns) verdict {
	v := verdict{Criterion: critPair, Seed: s.Seed, Status: notEvaluable}
	need := fmt.Sprintf("needs ARI(B, A draft) < %.2f and level-1 kept/found >= %.2f on both", pairMaxARI, pairMinKeptShare)
	if !answered(s.A) || !answered(s.B) {
		v.Detail = need + "; a lens has no answer with figures"
		return v
	}
	if s.A.Answer.Draft == nil {
		v.Detail = need + "; A wrote no draft (dry run), so B compared with nothing"
		return v
	}
	cmp := s.B.Answer.Overall.compareWith(s.A.Answer.Draft.Path)
	if cmp == nil || cmp.ARI == nil {
		v.Detail = need + "; B's answer has no index against " + s.A.Answer.Draft.Path
		return v
	}
	ka, okA := s.A.Answer.Overall.keptShare()
	kb, okB := s.B.Answer.Overall.keptShare()
	if !okA || !okB {
		v.Detail = fmt.Sprintf("%s; ARI %.3f, but a lens found no level-1 cluster", need, *cmp.ARI)
		return v
	}
	ok := *cmp.ARI < pairMaxARI && ka >= pairMinKeptShare && kb >= pairMinKeptShare
	v.Status = passFail(ok)
	v.Detail = fmt.Sprintf("%s; ARI %.3f over %d documents, kept/found A %.2f, B %.2f",
		need, *cmp.ARI, cmp.Compared, ka, kb)
	return v
}

// evalExcluding passes when the excluding lens's ARI against scheme is under
// excludingMaxARI.
func evalExcluding(s seedRuns, scheme string) verdict {
	v := verdict{Criterion: critExcluding, Seed: s.Seed, Status: notEvaluable}
	need := fmt.Sprintf("needs ARI vs %s < %.2f", scheme, excludingMaxARI)
	ari, why := schemeARI(s.Exc, scheme)
	if why != "" {
		v.Detail = fmt.Sprintf("%s; %s: %s", need, label(s.Exc), why)
		return v
	}
	v.Status = passFail(ari < excludingMaxARI)
	v.Detail = fmt.Sprintf("%s; %s: ARI %.3f", need, label(s.Exc), ari)
	return v
}

// schemeARI is r's level-1 ARI against scheme, or why there is none.
func schemeARI(r *runRecord, scheme string) (float64, string) {
	if r == nil {
		return 0, "not run"
	}
	if r.Error != "" {
		return 0, "call failed"
	}
	if !answered(r) {
		if r.Answer != nil && r.Answer.Note != "" {
			return 0, "no figures (" + r.Answer.Note + ")"
		}
		return 0, "no figures"
	}
	a := r.Answer.Overall.agreementWith(scheme)
	if a == nil {
		return 0, "no agreement with scheme " + scheme + " in the answer"
	}
	if a.ARI == nil {
		return 0, fmt.Sprintf("no ARI against %s (%d documents compared)", scheme, a.Compared)
	}
	return *a.ARI, ""
}

// answered: the call returned an answer with overall figures.
func answered(r *runRecord) bool {
	return r != nil && r.Error == "" && r.Answer != nil && r.Answer.Vectors && !r.Answer.Truncated && r.Answer.Overall != nil
}

func label(r *runRecord) string {
	if r == nil {
		return "?"
	}
	return r.Role + "=" + r.Lens
}

func passFail(ok bool) string {
	if ok {
		return pass
	}
	return fail
}
