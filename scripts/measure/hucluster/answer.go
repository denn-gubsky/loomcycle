package main

import (
	"encoding/json"
	"strings"
)

// clusterAnswer is the part of Document op=cluster's answer the driver reads.
// It mirrors internal/tools/builtin document_cluster.go (clusterReport) and
// document_cluster_figures.go (clusterOverall and the rest); the whole answer
// is also kept raw in the JSON output, so a field left out here is not lost.
// Restated, not imported: tools/builtin is the runtime, and this program talks
// to a running server over HTTP.
type clusterAnswer struct {
	Lens        string          `json:"lens"`
	LensVersion int             `json:"lens_version,omitempty"`
	Vectors     bool            `json:"vectors"`
	Note        string          `json:"note,omitempty"`
	EmbedModel  string          `json:"embed_model,omitempty"`
	DryRun      bool            `json:"dry_run"`
	Corpus      int             `json:"corpus"`
	Clustered   int             `json:"clustered"`
	Routed      int             `json:"routed"`
	Skipped     clusterSkipped  `json:"skipped"`
	Truncated   bool            `json:"truncated,omitempty"`
	Overall     *clusterOverall `json:"overall,omitempty"`
	Clusters    []clusterBrief  `json:"clusters"`
	Loose       int             `json:"loose"`
	Draft       *clusterDraft   `json:"draft,omitempty"`
}

type clusterSkipped struct {
	NoAnnotation int `json:"no_annotation"`
	MetadataOnly int `json:"metadata_only"`
	NoVector     int `json:"no_vector"`
	Unusable     int `json:"unusable"`
	LensZero     int `json:"lens_zero"`
}

func (s clusterSkipped) total() int {
	return s.NoAnnotation + s.MetadataOnly + s.NoVector + s.Unusable + s.LensZero
}

type clusterOverall struct {
	K          int                 `json:"k"`
	Silhouette *float64            `json:"silhouette,omitempty"`
	Coverage   float64             `json:"coverage"`
	Found      []int               `json:"found"`
	Kept       []int               `json:"kept"`
	Truncated  bool                `json:"truncated,omitempty"`
	LevelsCut  int                 `json:"levels_cut,omitempty"`
	Agreement  []clusterAgreement  `json:"agreement"`
	Compare    []clusterComparison `json:"compare,omitempty"`
}

type clusterAgreement struct {
	Scheme      string   `json:"scheme"`
	ARI         *float64 `json:"ari,omitempty"`
	Compared    int      `json:"compared"`
	Loose       int      `json:"loose"`
	Unplaced    int      `json:"unplaced"`
	MultiPlaced int      `json:"multi_placed"`
}

type clusterComparison struct {
	Draft     string   `json:"draft"`
	ARI       *float64 `json:"ari,omitempty"`
	Compared  int      `json:"compared"`
	OnlyHere  int      `json:"only_here"`
	OnlyThere int      `json:"only_there"`
}

// clusterBrief is a level-1 cluster without its exemplars, terms and overlap
// (those stay in the raw answer).
type clusterBrief struct {
	Key       string  `json:"key"`
	Name      string  `json:"name"`
	Size      int     `json:"size"`
	Stability float64 `json:"stability"`
}

type clusterDraft struct {
	Path       string `json:"path"`
	DocumentID string `json:"document_id"`
	Chunks     int    `json:"chunks"`
}

// agreementWith is the level-1 adjusted Rand index against the named scheme,
// matched without regard to case as the ontology matches scheme names.
func (o *clusterOverall) agreementWith(scheme string) *clusterAgreement {
	if o == nil {
		return nil
	}
	for i := range o.Agreement {
		if strings.EqualFold(o.Agreement[i].Scheme, scheme) {
			return &o.Agreement[i]
		}
	}
	return nil
}

// compareWith is the comparison against the draft at path.
func (o *clusterOverall) compareWith(path string) *clusterComparison {
	if o == nil {
		return nil
	}
	for i := range o.Compare {
		if o.Compare[i].Draft == path {
			return &o.Compare[i]
		}
	}
	return nil
}

// keptShare is kept/found at level 1; ok is false when nothing was found.
func (o *clusterOverall) keptShare() (float64, bool) {
	if o == nil || len(o.Found) == 0 || len(o.Kept) == 0 || o.Found[0] == 0 {
		return 0, false
	}
	return float64(o.Kept[0]) / float64(o.Found[0]), true
}

// lensEntry is one lens of describe_ontology's answer
// (internal/memory/ontology_lenses.go OntologyLens).
type lensEntry struct {
	Name        string   `json:"name"`
	Kind        string   `json:"kind,omitempty"`
	Anchors     []string `json:"anchors,omitempty"`
	Excluding   string   `json:"excluding,omitempty"`
	InForce     bool     `json:"in_force"`
	Issues      []string `json:"issues,omitempty"`
	EntryStatus string   `json:"entry_status,omitempty"`
}

// ontologyAnswer is the part of describe_ontology's answer -setup reads.
type ontologyAnswer struct {
	Exists    bool        `json:"exists"`
	Status    string      `json:"status"`
	Confirmed bool        `json:"confirmed"`
	Lenses    []lensEntry `json:"lenses,omitempty"`
}

// computeAnswer is the part of node_stats mode=compute's answer the report
// shows: the lens stage (document_lens_basis.go LensBasisReport).
type computeAnswer struct {
	Vectors bool   `json:"vectors"`
	Note    string `json:"note,omitempty"`
	Lenses  *struct {
		Lenses []struct {
			Lens    string `json:"lens"`
			Status  string `json:"status"`
			Reason  string `json:"reason,omitempty"`
			Version int    `json:"version,omitempty"`
			K       int    `json:"k,omitempty"`
			CorpusN int    `json:"corpus_n,omitempty"`
		} `json:"lenses"`
	} `json:"lenses,omitempty"`
}

// decode is json.Unmarshal into a fresh T.
func decode[T any](raw json.RawMessage) (*T, error) {
	v := new(T)
	if err := json.Unmarshal(raw, v); err != nil {
		return nil, err
	}
	return v, nil
}
