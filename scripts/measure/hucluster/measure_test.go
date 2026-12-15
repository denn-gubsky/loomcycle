package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "tok-do-not-print-3f9a"

func fp(f float64) *float64 { return &f }

// answerFig is what a canned cluster answer reports.
type answerFig struct {
	ari, coverage float64
	found, kept   int
	compareARI    *float64
}

func cannedAnswer(lens string, f answerFig, draft string, compare []string) map[string]any {
	overall := map[string]any{
		"k": f.found, "silhouette": 0.5, "coverage": f.coverage,
		"found": []int{f.found}, "kept": []int{f.kept},
		"agreement": []map[string]any{{"scheme": "Topics", "ari": f.ari, "compared": 400}},
	}
	if len(compare) > 0 {
		c := map[string]any{"draft": compare[0], "compared": 380}
		if f.compareARI != nil {
			c["ari"] = *f.compareARI
		}
		overall["compare"] = []map[string]any{c}
	}
	a := map[string]any{
		"lens": lens, "vectors": true, "dry_run": draft == "", "inputs": map[string]any{"lens": lens},
		"corpus": 500, "clustered": 480, "routed": 0,
		"skipped": map[string]any{"no_annotation": 15, "metadata_only": 5},
		"overall": overall, "clusters": []map[string]any{{"key": "c1", "name": "x", "size": 300, "stability": 0.8}},
		"loose": 100,
	}
	if draft != "" {
		a["draft"] = map[string]any{"path": draft, "document_id": "doc-" + lens, "chunks": 4}
	}
	return a
}

// fakeServer answers POST /v1/_document with canned answers per lens and
// records every request.
type fakeServer struct {
	mu       sync.Mutex
	figs     map[string]answerFig
	refuse   map[string]bool
	requests []map[string]any
	auth     []string
}

func (f *fakeServer) handler(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.URL.Path != "/v1/_document" {
		http.Error(w, "bad", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.requests = append(f.requests, body)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.mu.Unlock()
	var out any
	switch body["op"] {
	case "cluster":
		lens, _ := body["lens"].(string)
		if f.refuse[lens] {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "tool_refused", "error": "cluster: lens_unavailable: " + lens})
			return
		}
		draft := ""
		if name, ok := body["name"].(string); ok && body["dry_run"] != true {
			draft = "/taxonomies/.drafts/" + name
		}
		var compare []string
		if cd, ok := body["compare_drafts"].([]any); ok {
			for _, c := range cd {
				compare = append(compare, c.(string))
			}
		}
		out = cannedAnswer(lens, f.figs[lens], draft, compare)
	case "node_stats":
		out = map[string]any{"mode": "compute", "vectors": true,
			"lenses": map[string]any{"lenses": []map[string]any{{"lens": "stance", "status": "fitted", "version": 2, "k": 2, "corpus_n": 480}}}}
	case "describe_ontology":
		out = map[string]any{"exists": true, "status": "confirmed", "confirmed": true, "lenses": []map[string]any{
			{"name": "stance", "kind": "subspace", "anchors": []string{"a", "b"}, "in_force": true},
			{"name": "plain", "kind": "raw", "in_force": true},
			{"name": "notopics", "kind": "subspace", "anchors": []string{"a", "b"}, "excluding": "topics", "in_force": true},
		}}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (f *fakeServer) clusterRequests() []map[string]any {
	var out []map[string]any
	for _, r := range f.requests {
		if r["op"] == "cluster" {
			out = append(out, r)
		}
	}
	return out
}

var fixedNow = func() time.Time { return time.Date(2026, 12, 15, 9, 30, 0, 0, time.UTC) }

func getenv(name string) string {
	if name == "HUCLUSTER_TEST_TOKEN" {
		return testToken
	}
	return ""
}

type runOut struct {
	code           int
	stdout, stderr string
	files          map[string]string
}

func runAgainst(t *testing.T, f *fakeServer, extra ...string) runOut {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	out := t.TempDir()
	args := append([]string{"-base-url", srv.URL, "-token-env", "HUCLUSTER_TEST_TOKEN",
		"-lens-a", "stance", "-lens-b", "plain", "-lens-excluding", "notopics", "-out", out}, extra...)
	var so, se bytes.Buffer
	code := run(args, &so, &se, getenv, fixedNow)
	files := map[string]string{}
	entries, _ := os.ReadDir(out)
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(out, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = string(b)
	}
	return runOut{code, so.String(), se.String(), files}
}

func goodFigs() map[string]answerFig {
	return map[string]answerFig{
		"stance":   {ari: 0.12, coverage: 0.75, found: 6, kept: 4},
		"plain":    {ari: 0.40, coverage: 0.80, found: 8, kept: 5, compareARI: fp(0.18)},
		"notopics": {ari: 0.05, coverage: 0.70, found: 5, kept: 3},
	}
}

func TestRun_BComparesWithADraftOfTheSameSeed(t *testing.T) {
	f := &fakeServer{figs: goodFigs()}
	got := runAgainst(t, f)
	if got.code != 0 {
		t.Fatalf("exit %d, stderr %s", got.code, got.stderr)
	}
	reqs := f.clusterRequests()
	if len(reqs) != 6 {
		t.Fatalf("%d cluster calls, want 6 (3 lenses x 2 seeds)", len(reqs))
	}
	for i, seed := range []float64{1, 2} {
		a, b, x := reqs[i*3], reqs[i*3+1], reqs[i*3+2]
		wantA := fmt.Sprintf("hu-stance-s%d-20261215-093000", int(seed))
		if a["lens"] != "stance" || a["seed"] != seed || a["name"] != wantA || a["scope"] != "tenant" || a["dry_run"] != false {
			t.Errorf("A request %v", a)
		}
		if _, ok := a["compare_drafts"]; ok {
			t.Errorf("A carries compare_drafts: %v", a)
		}
		cd, _ := b["compare_drafts"].([]any)
		if b["lens"] != "plain" || len(cd) != 1 || cd[0] != "/taxonomies/.drafts/"+wantA {
			t.Errorf("B request %v, want compare_drafts [%s]", b, "/taxonomies/.drafts/"+wantA)
		}
		if _, ok := x["compare_drafts"]; ok || x["lens"] != "notopics" {
			t.Errorf("excluding request %v", x)
		}
	}
	for _, v := range []string{"hucluster-20261215-093000.json", "hucluster-20261215-093000.md"} {
		if _, ok := got.files[v]; !ok {
			t.Errorf("missing output %s; have %v", v, got.files)
		}
	}
	var res result
	if err := json.Unmarshal([]byte(got.files["hucluster-20261215-093000.json"]), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Verdicts) != 6 {
		t.Fatalf("%d verdicts, want 6", len(res.Verdicts))
	}
	for _, v := range res.Verdicts {
		if v.Status != pass {
			t.Errorf("seed %d %s: %s (%s), want pass", v.Seed, v.Criterion, v.Status, v.Detail)
		}
	}
}

func TestRun_FailedCriterionStillExitsZeroAndIsRecorded(t *testing.T) {
	figs := goodFigs()
	figs["notopics"] = answerFig{ari: 0.35, coverage: 0.9, found: 5, kept: 4}
	got := runAgainst(t, &fakeServer{figs: figs})
	if got.code != 0 {
		t.Fatalf("exit %d, want 0: a failed criterion is a finding", got.code)
	}
	md := got.files["hucluster-20261215-093000.md"]
	if !strings.Contains(md, "seed 1, "+critExcluding+": **FAIL**") || !strings.Contains(md, "ARI 0.350") {
		t.Errorf("report does not record the failure plainly:\n%s", md)
	}
	if !strings.Contains(got.stdout, "seed 2 "+critExcluding+": fail") {
		t.Errorf("stdout %q", got.stdout)
	}
}

func TestRun_TokenNeverPrintedOrWritten(t *testing.T) {
	f := &fakeServer{figs: goodFigs(), refuse: map[string]bool{"plain": true}}
	got := runAgainst(t, f, "-compute")
	for where, s := range map[string]string{"stdout": got.stdout, "stderr": got.stderr} {
		if strings.Contains(s, testToken) {
			t.Errorf("%s holds the token", where)
		}
	}
	for name, s := range got.files {
		if strings.Contains(s, testToken) {
			t.Errorf("%s holds the token", name)
		}
	}
	for _, a := range f.auth {
		if a != "Bearer "+testToken {
			t.Fatalf("Authorization %q, want the bearer from the named env var", a)
		}
	}
}

func TestRun_EmptyTokenEnvIsAUsageErrorNamingTheVariable(t *testing.T) {
	var so, se bytes.Buffer
	code := run([]string{"-token-env", "HUCLUSTER_UNSET", "-lens-a", "a", "-lens-b", "b", "-lens-excluding", "c",
		"-out", t.TempDir()}, &so, &se, getenv, fixedNow)
	if code != 2 || !strings.Contains(se.String(), "$HUCLUSTER_UNSET is empty") {
		t.Fatalf("exit %d, stderr %q", code, se.String())
	}
}

func TestRun_RefusesOutDirInsideACheckout(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, ".git"), []byte("gitdir: elsewhere\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &fakeServer{figs: goodFigs()}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	defer srv.Close()
	var so, se bytes.Buffer
	code := run([]string{"-base-url", srv.URL, "-token-env", "HUCLUSTER_TEST_TOKEN", "-lens-a", "stance",
		"-lens-b", "plain", "-lens-excluding", "notopics", "-out", filepath.Join(repo, "results", "x")},
		&so, &se, getenv, fixedNow)
	if code != 2 || !strings.Contains(se.String(), "inside the git checkout") {
		t.Fatalf("exit %d, stderr %q", code, se.String())
	}
	if len(f.requests) != 0 {
		t.Errorf("%d requests made before the refusal", len(f.requests))
	}
	if _, err := os.Stat(filepath.Join(repo, "results")); !os.IsNotExist(err) {
		t.Errorf("output directory created inside the checkout: %v", err)
	}
}

func TestRun_DryRunWritesNoDraftAndLeavesPairNotEvaluable(t *testing.T) {
	f := &fakeServer{figs: goodFigs()}
	got := runAgainst(t, f, "-dry-run", "-seeds", "7")
	if got.code != 0 {
		t.Fatalf("exit %d: %s", got.code, got.stderr)
	}
	for _, r := range f.clusterRequests() {
		if r["dry_run"] != true || r["name"] != nil || r["compare_drafts"] != nil || r["seed"] != float64(7) {
			t.Errorf("dry-run request %v", r)
		}
	}
	var res result
	if err := json.Unmarshal([]byte(got.files["hucluster-20261215-093000.json"]), &res); err != nil {
		t.Fatal(err)
	}
	st := map[string]string{}
	for _, v := range res.Verdicts {
		st[v.Criterion] = v.Status
	}
	want := map[string]string{critSubspace: pass, critPair: notEvaluable, critExcluding: pass}
	for k, w := range want {
		if st[k] != w {
			t.Errorf("%s = %s, want %s", k, st[k], w)
		}
	}
}

func TestRun_RefusedCallExitsNonZeroAndKeepsTheOtherRuns(t *testing.T) {
	f := &fakeServer{figs: goodFigs(), refuse: map[string]bool{"stance": true}}
	got := runAgainst(t, f, "-seeds", "1")
	if got.code != 1 {
		t.Fatalf("exit %d, want 1 on a refused call", got.code)
	}
	var res result
	if err := json.Unmarshal([]byte(got.files["hucluster-20261215-093000.json"]), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Runs) != 3 || !strings.Contains(res.Runs[0].Error, "lens_unavailable") || res.Runs[1].Error != "" {
		t.Fatalf("runs %+v", res.Runs)
	}
	// B ran without A's draft: nothing to compare with.
	if reqs := f.clusterRequests(); reqs[1]["compare_drafts"] != nil {
		t.Errorf("B compared with a draft A never wrote: %v", reqs[1])
	}
}

func TestRun_ComputeRunsBeforeTheClustering(t *testing.T) {
	f := &fakeServer{figs: goodFigs()}
	got := runAgainst(t, f, "-compute", "-seeds", "1")
	if got.code != 0 {
		t.Fatalf("exit %d: %s", got.code, got.stderr)
	}
	first := f.requests[0]
	if first["op"] != "node_stats" || first["mode"] != "compute" || first["scheme"] != nil {
		t.Fatalf("first request %v, want node_stats mode=compute with no scheme", first)
	}
	// node_stats takes no scope (it is always the tenant's): the server's
	// argument check refuses the whole call when one is sent.
	if _, ok := first["scope"]; ok {
		t.Errorf("first request %v carries scope, which node_stats refuses", first)
	}
	if !strings.Contains(got.files["hucluster-20261215-093000.md"], "| stance | fitted | 2 |") {
		t.Errorf("report lacks the lens basis table")
	}
}

func TestRun_SetupOnlyReadsTheOntology(t *testing.T) {
	f := &fakeServer{}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	defer srv.Close()
	var so, se bytes.Buffer
	code := run([]string{"-setup", "-base-url", srv.URL, "-token-env", "HUCLUSTER_TEST_TOKEN",
		"-lens-a", "stance", "-lens-b", "plain", "-lens-excluding", "notopics"}, &so, &se, getenv, fixedNow)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, se.String())
	}
	if len(f.requests) != 1 || f.requests[0]["op"] != "describe_ontology" {
		t.Fatalf("requests %v, want one describe_ontology", f.requests)
	}
	out := so.String()
	for _, want := range []string{"A=stance: in force, subspace, 2 anchors", `B=plain: kind "raw", want subspace`,
		"excluding=notopics: in force", "not ready"} {
		if !strings.Contains(out, want) {
			t.Errorf("setup output lacks %q:\n%s", want, out)
		}
	}
}

func rec(role, lens string, f answerFig, draft string, compare ...string) *runRecord {
	raw, _ := json.Marshal(cannedAnswer(lens, f, draft, compare))
	a, _ := decode[clusterAnswer](raw)
	return &runRecord{Role: role, Lens: lens, Answer: a}
}

func TestEvaluate_Thresholds(t *testing.T) {
	const d = "/taxonomies/.drafts/a"
	cases := []struct {
		name               string
		a, b, x            answerFig
		draft              string
		sub, pair, exclude string
	}{
		{"all pass", answerFig{0.29, 0.70, 4, 2, nil}, answerFig{0.5, 0.5, 4, 2, fp(0.29)}, answerFig{0.19, 0.5, 4, 2, nil}, d, pass, pass, pass},
		{"one subspace lens is enough", answerFig{0.5, 0.9, 4, 2, nil}, answerFig{0.1, 0.71, 4, 2, fp(0.1)}, answerFig{0.1, 0.5, 4, 2, nil}, d, pass, pass, pass},
		{"ARI at the bound fails", answerFig{0.3, 0.9, 4, 4, nil}, answerFig{0.3, 0.9, 4, 4, fp(0.3)}, answerFig{0.2, 0.9, 4, 4, nil}, d, fail, fail, fail},
		{"low coverage fails", answerFig{0.1, 0.69, 4, 4, nil}, answerFig{0.1, 0.5, 4, 4, fp(0.1)}, answerFig{0.1, 0.9, 4, 4, nil}, d, fail, pass, pass},
		{"too few clusters kept fails the pair", answerFig{0.1, 0.9, 5, 2, nil}, answerFig{0.1, 0.9, 4, 4, fp(0.1)}, answerFig{0.1, 0.9, 4, 4, nil}, d, pass, fail, pass},
		{"no draft leaves the pair not evaluable", answerFig{0.1, 0.9, 4, 4, nil}, answerFig{0.1, 0.9, 4, 4, nil}, answerFig{0.1, 0.9, 4, 4, nil}, "", pass, notEvaluable, pass},
		{"no compare ARI leaves the pair not evaluable", answerFig{0.1, 0.9, 4, 4, nil}, answerFig{0.1, 0.9, 4, 4, nil}, answerFig{0.1, 0.9, 4, 4, nil}, d, pass, notEvaluable, pass},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cmp []string
			if tc.draft != "" {
				cmp = []string{tc.draft}
			}
			s := seedRuns{Seed: 1, A: rec(roleA, "a", tc.a, tc.draft), B: rec(roleB, "b", tc.b, "", cmp...), Exc: rec(roleExc, "x", tc.x, "")}
			got := evaluate(s, "topics")
			for i, want := range []string{tc.sub, tc.pair, tc.exclude} {
				if got[i].Status != want {
					t.Errorf("%s = %s (%s), want %s", got[i].Criterion, got[i].Status, got[i].Detail, want)
				}
			}
		})
	}
}

func TestEvaluate_NoVectorsIsNotEvaluable(t *testing.T) {
	nv := &runRecord{Role: roleA, Lens: "a", Answer: &clusterAnswer{Vectors: false, Note: "no vectors here"}}
	s := seedRuns{Seed: 1, A: nv, B: &runRecord{Role: roleB, Lens: "b", Error: "x"}, Exc: nv}
	for _, v := range evaluate(s, "topics") {
		if v.Status != notEvaluable {
			t.Errorf("%s = %s, want not_evaluable", v.Criterion, v.Status)
		}
	}
}
