package builtin

import (
	"fmt"
	"strings"
	"testing"
	"time"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// seedOpenProposals adds n proposed chunks to the tenant ontology document directly,
// standing in for n earlier filings. It returns their ids.
func seedOpenProposals(t *testing.T, f changeFixture, n int) []string {
	t.Helper()
	read := f.read()
	key, _, err := f.d.ontologyTenantKey(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, n)
	now := time.Now().UnixNano()
	for i := range n {
		id := fmt.Sprintf("seed%05d", i)
		if err := f.d.exec(f.ctx, key, `INSERT INTO chunks (id, document_id, parent_id, position, status, title, created_at, updated_at, revision)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1)`, id, read.DocumentID, read.RootChunkID, 1000+i, memrank.OntologyStatusProposed,
			fmt.Sprintf("Seed %d", i), now, now); err != nil {
			t.Fatalf("seed: %v", err)
		}
		ids = append(ids, id)
	}
	return ids
}

// TestProposalQuota_ATenantHoldsAtMost2000OpenProposedChunks (ruling R15): the tenant
// cap counts proposed chunks in the ontology, refuses propose_entity, propose_subject
// and import_scheme past it with proposal_quota, and a ruling on an open proposal
// frees room (code review 2026-11-29, F-2).
func TestProposalQuota_ATenantHoldsAtMost2000OpenProposedChunks(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD)
	open := len(f.read().Proposals)
	seeded := seedOpenProposals(t, f, proposalQuotaTenant-open-1)

	if _, r := f.propose(map[string]any{"name": "Last Fitting"}); r.IsError {
		t.Fatalf("the proposal that fills the cap was refused: %s", r.Text)
	}
	for op, v := range map[string]map[string]any{
		"propose_entity":  {"op": "propose_entity", "name": "One Too Many"},
		"propose_subject": {"op": "propose_subject", "subject": "Somebody", "natural_key": "person:somebody"},
		"import_scheme":   {"op": "import_scheme", "markdown": "# colours\n\n- red\n- green\n"},
	} {
		_, r := f.do(f.agent, v)
		if !r.IsError || !strings.Contains(r.Text, proposalQuotaCode) {
			t.Errorf("%s past the tenant cap: %q, want a %s refusal", op, r.Text, proposalQuotaCode)
		}
	}

	key, _, _ := f.d.ontologyTenantKey(f.ctx)
	if err := f.d.exec(f.ctx, key, `UPDATE chunks SET status = 'rejected' WHERE id = ?`, seeded[0]); err != nil {
		t.Fatal(err)
	}
	if _, r := f.propose(map[string]any{"name": "Room Again"}); r.IsError {
		t.Errorf("a rejection did not free room: %s", r.Text)
	}
}

// TestProposalQuota_ARunFilesAtMost600ProposedChunks: a run's filings are counted in
// chunks (a whole scheme is its header and each concept) and refused past 600, while
// another run is not held by them.
func TestProposalQuota_ARunFilesAtMost600ProposedChunks(t *testing.T) {
	f := newChangeFixture(t, retiredOntologyMD)
	run := "run-1" // inRunCtx's run
	out, r := f.do(f.agent, map[string]any{"op": "propose_entity", "section": "schemes", "name": "colours",
		"concepts": []map[string]any{{"name": "red"}, {"name": "green", "children": []map[string]any{{"name": "lime"}}}}})
	if r.IsError {
		t.Fatalf("propose a scheme: %s", r.Text)
	}
	if got := f.d.proposalRuns.filed(run); got != 4 {
		t.Errorf("the run is counted %d chunks for a scheme of three concepts (%v), want 4", got, out)
	}
	f.d.proposalRuns.add(run, proposalQuotaRun-4-1, time.Now())
	if _, r := f.propose(map[string]any{"name": "Six Hundredth"}); r.IsError {
		t.Fatalf("the 600th chunk was refused: %s", r.Text)
	}
	_, r = f.do(f.agent, map[string]any{"op": "propose_subject", "subject": "Somebody", "natural_key": "person:somebody"})
	if !r.IsError || !strings.Contains(r.Text, proposalQuotaCode) || !strings.Contains(r.Text, "per run") {
		t.Errorf("the 601st chunk: %q, want a per-run %s refusal", r.Text, proposalQuotaCode)
	}
	other := tools.WithRunID(f.agent, "run-2")
	if _, r := f.do(other, map[string]any{"op": "propose_entity", "name": "Another Run"}); r.IsError {
		t.Errorf("another run was held by run-1's count: %s", r.Text)
	}
}
