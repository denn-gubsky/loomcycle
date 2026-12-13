package builtin

// document_taxonomy_mount.go — what the Path tool's /taxonomies mount asks of the
// Document tool (RFC HU P2): the schemes of the tenant's confirmed ontology with their
// concepts, to name the mount's folders, and SchemeTree, to list a folder's documents.
// The mount stores nothing: every answer is computed from the ontology and the live
// placements at the time of the call.

import (
	"context"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// TaxonomyMountScheme is a scheme as the mount names it.
type TaxonomyMountScheme struct {
	Name    string
	ChunkID string
	Retired bool
	// Concepts in the scheme's order, each with its path from the scheme's top.
	Concepts []TaxonomyMountConcept
}

// TaxonomyMountConcept is one concept of a scheme.
type TaxonomyMountConcept struct {
	ChunkID string
	Tag     string
	Name    string
	// Path is the concept's names from the scheme's top level down to itself.
	Path    []string
	Retired bool
}

// TaxonomySchemes lists the schemes of the tenant's confirmed ontology for the caller
// in ctx, held to what a tree read needs (schemeTreeAccess). An ontology that is not
// confirmed has no scheme in force, so it lists none.
func (d *Document) TaxonomySchemes(ctx context.Context) ([]TaxonomyMountScheme, error) {
	_, read, _, err := d.schemeTreeAccess(ctx)
	if err != nil {
		return nil, err
	}
	if !read.Confirmed {
		return nil, nil
	}
	out := make([]TaxonomyMountScheme, 0, len(read.Schemes))
	for _, s := range read.Schemes {
		ms := TaxonomyMountScheme{Name: s.Name, ChunkID: s.ChunkID, Retired: s.EntryStatus == memrank.OntologyStatusRetired}
		for _, c := range s.Concepts {
			ms.Concepts = append(ms.Concepts, TaxonomyMountConcept{ChunkID: c.ChunkID, Tag: c.Tag, Name: c.Name,
				Path: append([]string(nil), c.Path...), Retired: c.EntryStatus == memrank.OntologyStatusRetired})
		}
		out = append(out, ms)
	}
	return out, nil
}
