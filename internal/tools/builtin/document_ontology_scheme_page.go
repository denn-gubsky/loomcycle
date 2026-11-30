package builtin

// document_ontology_scheme_page.go — one scheme's concepts, a page at a time (RFC GM
// P1.5 condition 9, owner ruling 7).
//
// A scheme document may hold 50,000 concepts, so GET /v1/_ontology and describe_ontology
// cut each scheme at memrank.SchemeWireConcepts and say where they stopped. The rest is
// read here: GET /v1/_ontology/schemes/concepts and describe_ontology with `scheme` both
// call SchemeConceptsPage, so the two cannot page differently.
//
// The page is cut from the cached read, never from a query of its own: a cursor then
// names a position in exactly the order the reader produced (preorder, so a broader
// concept always comes before its narrower ones), and content_version tells a caller
// paging across an edit that the pages came from two ontologies.

import (
	"context"
	"errors"
	"fmt"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// SchemeConceptPage is one page of a scheme's concepts.
type SchemeConceptPage struct {
	Scheme string `json:"scheme"`
	// DocumentID is the document holding the concepts: the scheme document, or the main
	// ontology document for a scheme whose concepts are inline under its entry.
	DocumentID     string                    `json:"document_id"`
	ContentVersion string                    `json:"content_version,omitempty"`
	Total          int                       `json:"total"`
	Concepts       []memrank.OntologyConcept `json:"concepts"`
	// Next is the chunk id to pass as `after` for the next page; absent on the last.
	Next string `json:"next,omitempty"`
}

// The page's refusals. Callers map them to their own error shapes (HTTP status codes,
// the tool's error kinds).
var (
	ErrSchemeConceptsLimit = fmt.Errorf("limit must be 1 to %d", memrank.SchemeWireConcepts)
	ErrSchemeNotInForce    = errors.New("no scheme of that name is in force")
	ErrSchemeCursorStale   = errors.New("after names no concept of that scheme")
	// ErrSchemeReadPartial: the scheme is not in the read, and the read is partial, so
	// it may be missing only because a body could not be read. Retry.
	ErrSchemeReadPartial = errors.New("the ontology could not be read completely")
)

// SchemeConceptsPage returns up to limit concepts of scheme name after the concept
// whose chunk id is after ("" = from the first). confirmedOnly restricts the schemes to
// those a confirmed ontology puts in force, as describe_ontology lists them; without it
// a draft's schemes are paged too, as GET /v1/_ontology lists them.
//
// Finding the cursor is a scan of the scheme: at most 50,000 comparisons a page, well
// under the cost of the answer itself.
func SchemeConceptsPage(read OntologyRead, confirmedOnly bool, name, after string, limit int) (SchemeConceptPage, error) {
	if limit < 1 || limit > memrank.SchemeWireConcepts {
		return SchemeConceptPage{}, ErrSchemeConceptsLimit
	}
	var scheme *memrank.OntologyScheme
	if read.Confirmed || !confirmedOnly {
		for i := range read.Schemes {
			if read.Schemes[i].Name == name {
				scheme = &read.Schemes[i]
				break
			}
		}
	}
	if scheme == nil {
		if read.partial {
			return SchemeConceptPage{}, ErrSchemeReadPartial
		}
		return SchemeConceptPage{}, ErrSchemeNotInForce
	}
	start := 0
	if after != "" {
		start = -1
		for i, c := range scheme.Concepts {
			if c.ChunkID == after {
				start = i + 1
				break
			}
		}
		if start < 0 {
			return SchemeConceptPage{}, ErrSchemeCursorStale
		}
	}
	end := min(start+limit, len(scheme.Concepts))
	page := SchemeConceptPage{
		Scheme: scheme.Name, DocumentID: scheme.Document, ContentVersion: read.ContentVersion,
		Total: len(scheme.Concepts),
		// A copy: the read is shared through the ontology cache.
		Concepts: append([]memrank.OntologyConcept{}, scheme.Concepts[start:end]...),
	}
	if page.DocumentID == "" {
		page.DocumentID = read.DocumentID
	}
	if end < len(scheme.Concepts) {
		page.Next = scheme.Concepts[end-1].ChunkID
	}
	return page, nil
}

// TenantSchemeConceptsPage is SchemeConceptsPage over the tenant's cached ontology read,
// for the operator route: a draft's schemes are paged, as GET /v1/_ontology lists them.
// An ontology that could not be read is ErrSchemeReadPartial.
func (d *Document) TenantSchemeConceptsPage(ctx context.Context, name, after string, limit int) (SchemeConceptPage, error) {
	read, ok := d.tenantOntologyRead(ctx)
	if !ok {
		return SchemeConceptPage{}, ErrSchemeReadPartial
	}
	return SchemeConceptsPage(read, false, name, after, limit)
}

// cutDescribedSchemes cuts each described scheme over memrank.SchemeWireConcepts as
// memrank.CutSchemesForWire cuts a read's, after every per-concept addition (policy,
// counts, statistics) is made: those are computed over the whole scheme, so a scheme's
// members and its policy do not change with the cut.
func cutDescribedSchemes(out *ontologyDescription) {
	for i := range out.Schemes {
		s := &out.Schemes[i]
		if len(s.Concepts) <= memrank.SchemeWireConcepts {
			continue
		}
		s.ConceptsTotal = len(s.Concepts)
		s.ConceptsNext = s.Concepts[memrank.SchemeWireConcepts-1].ChunkID
		s.Concepts = s.Concepts[:memrank.SchemeWireConcepts:memrank.SchemeWireConcepts]
	}
}

// describeSchemePageResult answers describe_ontology with `scheme`: that scheme's
// concepts, paged, from a confirmed ontology only, as describe_ontology lists schemes.
// limit 0 is the default page: the tool's limit is an integer, so an absent limit and
// limit 0 read the same.
func describeSchemePageResult(read OntologyRead, in docInput) (tools.Result, error) {
	limit := in.Limit
	if limit == 0 {
		limit = memrank.SchemeWireConcepts
	}
	page, err := SchemeConceptsPage(read, true, in.Scheme, in.After, limit)
	switch {
	case errors.Is(err, ErrSchemeConceptsLimit):
		return errValidation("describe_ontology: "+err.Error(), "Pass a limit from 1 to 500, or omit it for 500."), nil
	case errors.Is(err, ErrSchemeNotInForce):
		return errNotFound(fmt.Sprintf("describe_ontology: no scheme %q is in force", in.Scheme),
			"Name a scheme from describe_ontology's schemes (a confirmed ontology's)."), nil
	case errors.Is(err, ErrSchemeCursorStale):
		return errBusiness(fmt.Sprintf("describe_ontology: after %q names no concept of scheme %q; the scheme changed since that page", in.After, in.Scheme),
			"Page the scheme again from the start: omit after."), nil
	case errors.Is(err, ErrSchemeReadPartial):
		return errTransient("describe_ontology: the tenant ontology could not be read completely", "Retry the call; a store fault is usually transient."), nil
	case err != nil:
		return errFrom("describe_ontology: "+err.Error(), err), nil
	}
	return jsonResult(page)
}
