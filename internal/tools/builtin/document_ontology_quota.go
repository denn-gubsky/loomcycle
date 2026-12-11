package builtin

// document_ontology_quota.go — caps on the ontology proposals one tenant holds open and
// one run files (code review 2026-11-29, F-2; the owner's ruling R15 of 2026-12-01).
//
// propose_entity, import_scheme and propose_subject need no tenant grant, by design: a
// proposal is inert. But every proposal is a chunk of the one ontology the whole tenant
// reads, and import_scheme files up to 500 at a time, so an agent looping on them could
// grow the document toward its read cap and flood the review queue. These caps bound
// that. They are counted in chunks, not calls, and are fixed: no config key.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

const (
	// proposalQuotaTenant is the most proposed chunks a tenant's ontology may hold open.
	// Accepting or rejecting a proposal takes it out of the count.
	proposalQuotaTenant = 2000
	// proposalQuotaRun is the most proposed chunks one run (its root, with every
	// sub-agent) may file.
	proposalQuotaRun = 600
	// proposalQuotaCode leads the refusal's text, as other document refusals lead with
	// their code.
	proposalQuotaCode = "proposal_quota"
	// proposalRunTTL is how long a run's count is kept after its last filing.
	proposalRunTTL = 24 * time.Hour
)

// proposalRunCounts is what each root run has filed, kept in memory: a run runs on one
// replica, and a count lost to a restart only makes the cap looser for that run.
type proposalRunCounts struct {
	mu sync.Mutex
	m  map[string]*proposalRunCount
}

type proposalRunCount struct {
	n    int
	last time.Time
}

func (p *proposalRunCounts) filed(run string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c := p.m[run]; c != nil {
		return c.n
	}
	return 0
}

func (p *proposalRunCounts) add(run string, n int, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]*proposalRunCount{}
	}
	// Forget runs that filed nothing for a day, so the map holds the recent runs only.
	for id, c := range p.m {
		if now.Sub(c.last) > proposalRunTTL {
			delete(p.m, id)
		}
	}
	c := p.m[run]
	if c == nil {
		c = &proposalRunCount{}
		p.m[run] = c
	}
	c.n += n
	c.last = now
}

// proposedChunkCount is the chunks a propose_entity call files: a whole scheme's
// header chunk and each of its concepts, else one.
func proposedChunkCount(in docInput) int {
	if strings.EqualFold(strings.TrimSpace(in.Section), memrank.SectionSchemes) && wantsWholeScheme(in) {
		return 1 + len(memrank.OutlineOf(in.Concepts))
	}
	return 1
}

// withProposalQuota is fileProposals for an op that resolves the tenant ontology's
// scope itself. When there is none to resolve, the op answers that on its own.
func (d *Document) withProposalQuota(ctx context.Context, op string, n int, file func() (tools.Result, error)) (tools.Result, error) {
	key, _, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return file()
	}
	return d.fileProposals(ctx, key, op, n, file)
}

// fileProposals runs file, which files n proposed chunks into the tenant ontology, when
// both caps leave room for them, and counts them against the run when it succeeds. The
// check and the filing are not one atomic step: filings running at the same moment can
// each pass the count and overshoot the cap by what they file. The cap bounds a loop of
// filings, which is the abuse, not a burst of a few.
func (d *Document) fileProposals(ctx context.Context, key sqlmem.ScopeKey, op string, n int, file func() (tools.Result, error)) (tools.Result, error) {
	run := tools.RunIdentity(ctx).RootRunID
	if run == "" {
		run = tools.RunID(ctx)
	}
	if run != "" {
		if filed := d.proposalRuns.filed(run); filed+n > proposalQuotaRun {
			return errBusiness(fmt.Sprintf("%s: %s: this run has filed %d proposed entries; %d more would pass the limit of %d per run",
				op, proposalQuotaCode, filed, n, proposalQuotaRun),
				"Stop proposing in this run; an operator reviews what was filed."), nil
		}
	}
	open, err := d.openProposalCount(ctx, key)
	if err != nil {
		return errFrom(op+": could not count the open proposals, so nothing was filed: "+err.Error(), err), nil
	}
	if open+n > proposalQuotaTenant {
		return errBusiness(fmt.Sprintf("%s: %s: the tenant ontology holds %d open proposed entries; %d more would pass the limit of %d",
			op, proposalQuotaCode, open, n, proposalQuotaTenant),
			"Wait until an operator accepts or rejects the open proposals in the Ontology page."), nil
	}
	res, err := file()
	if err == nil && !res.IsError && run != "" {
		d.proposalRuns.add(run, n, time.Now())
	}
	return res, err
}

// openProposalCount is the chunks with the proposed status in the tenant ontology's
// documents (the main one and its scheme documents). A tenant with no ontology document
// holds none.
func (d *Document) openProposalCount(ctx context.Context, key sqlmem.ScopeKey) (int, error) {
	docs, err := d.ontologyDocSet(noWrites(ctx), key)
	if err != nil {
		return 0, err
	}
	ids := docs.ids()
	if len(ids) == 0 {
		return 0, nil
	}
	ph, args := inPlaceholders(ids)
	res, err := d.query(ctx, key, `SELECT count(*) FROM chunks WHERE chunks.deleted_at IS NULL AND status = ? AND document_id IN (`+ph+`)`,
		append([]any{memrank.OntologyStatusProposed}, args...)...)
	if err != nil {
		return 0, err
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return 0, nil
	}
	return asInt(res.Rows[0][0]), nil
}
