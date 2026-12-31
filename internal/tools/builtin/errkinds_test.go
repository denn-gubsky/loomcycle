package builtin

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// classifiedToolFiles are the files of the tools whose failures are classified:
// every failure they return carries a category. Grow the list as more tools
// are migrated; never shrink it.
var classifiedToolFiles = []string{
	// Document
	"document.go", "document_acl.go", "document_app_ontology.go", "document_checkout.go", "document_change_feed.go", "document_copy.go", "document_copy_settle.go", "document_move.go", "document_duplicates.go", "document_mark_source.go", "document_citations.go", "document_classify.go", "document_classify_tree.go", "document_classify_write.go", "document_cross_scope.go", "document_cutid.go", "document_deadlink.go", "document_deleted.go", "document_soft_delete.go", "document_restore.go", "document_purge_deleted.go", "document_entity.go", "document_feed_view.go", "document_memory_filter.go",
	"document_fact_home.go", "document_fact_index.go", "document_import_source.go", "document_graph.go", "document_hit_nav.go", "document_lineage.go", "document_graph_body.go", "document_image.go", "document_index_text.go", "document_derive_units.go", "document_reindex.go", "document_units.go", "document_untrusted.go",
	"document_labels.go", "document_ontology_release_diff.go", "document_mermaid.go", "document_ontology.go", "document_plane_split.go", "document_ontology_fields.go", "document_ontology_describe.go", "document_ontology_content.go", "document_ontology_release.go", "document_release.go", "document_release_read.go", "document_release_diff.go", "document_release_copy.go", "document_release_erasure.go", "document_ontology_release_erasure.go", "document_ontology_counts.go", "document_ontology_overlay.go", "document_ontology_plan.go", "document_ontology_plan_counts.go", "document_ontology_plan_proposal.go", "document_ontology_rename_job.go", "document_ontology_rename_job_plan.go", "document_ontology_retag_job_plan.go", "document_ontology_rename_scopes.go", "document_ontology_rename_steps.go", "document_ontology_retag_job.go", "document_ontology_job_status.go", "document_ontology_rollback.go", "document_node_stats.go", "document_node_growth.go", "document_node_misfits.go", "document_node_split.go", "document_node_assign.go", "document_node_definitions.go", "document_lens_basis.go", "document_node_stats_lens.go", "document_cluster.go", "document_cluster_edit.go", "document_cluster_corpus.go", "document_cluster_figures.go", "document_cluster_draft.go", "document_concept_candidates.go", "document_measure.go", "document_measure_read.go", "document_measure_period.go", "document_measure_declared.go", "document_measure_declared_read.go", "document_memberships.go", "document_place.go", "document_lineage_concepts.go", "document_search_baseline.go", "document_policy.go", "document_ontology_guard.go", "document_ontology_identity.go", "document_ontology_schemes.go", "document_ontology_scheme_proposal.go", "document_ontology_change_proposal.go", "document_ontology_change_accept.go", "document_ontology_entry_proposal.go", "document_ontology_fingerprint.go", "document_import_scheme.go", "document_ontology_instances.go", "document_ontology_retired.go", "document_ontology_delete.go", "document_ontology_docset.go", "document_ontology_scheme_read.go", "document_ontology_scheme_doc_proposals.go", "document_ontology_scheme_doc_create.go", "document_ontology_scheme_page.go", "document_ontology_scheme_tree.go", "document_ontology_placements.go", "document_taxonomy_mount.go", "document_ontology_scheme_move.go", "document_ontology_locked.go", "document_ontology_usage.go", "document_relation_gate.go", "document_ontology_signals.go", "document_ontology_signals_maintain.go", "document_ontology_signals_fields.go", "document_ontology_questions.go", "document_ontology_questions_withhold.go", "document_ontology_questions_run.go", "document_ontology_merge_job.go", "document_ontology_concept_merge.go", "document_ontology_unmerge.go", "document_ontology_quota.go", "document_import_scheme_into.go", "document_import_scheme_accept.go", "document_scheme_draft_link.go", "document_lens_map.go", "document_scheme_placements_job.go",
	"document_profile_cleanup.go", "document_projection.go", "document_projection_umap.go", "document_render.go", "document_prune.go", "document_remember.go", "document_search_filter.go", "document_search_facets.go", "document_schema_stamp.go", "document_sections.go", "document_snapshot.go", "document_subject_proposal.go", "document_subject_refs.go", "document_subject_changes.go", "document_subject_merge.go", "document_subject_principal.go", "document_review.go", "document_review_policy.go", "document_review_judge.go", "document_review_agreement.go",
	"document_sync.go", "document_sync_binding.go", "document_sync_base.go", "document_sync_git.go", "document_sync_git_folder.go", "document_sync_git_ops.go", "document_sync_git_repo.go", "document_sync_merge.go", "document_sync_push.go", "document_sync_splice.go", "document_sync_trigger.go", "document_sync_head.go", "document_sync_conflicts.go", "document_sync_git_folder_both.go", "document_sync_git_images.go", "document_statements.go", "document_statement_methods.go", "document_maintain_statement.go", "document_edge_kinds.go", "document_relation_retrieval.go", "document_editions.go", "document_anchor_gate.go", "document_definitional.go", "document_boilerplate.go", "document_lease.go", "document_annotations.go", "document_annotation_summary.go", "document_annotation_folders.go", "document_path_listing.go", "document_annotation_nodes.go", "document_annotation_search.go", "document_annotation_repair.go", "document_annotation_status_repair.go", "document_audience.go", "document_bridge.go", "document_mentions.go", "document_relation_gate.go", "document_user_root.go", "document_verbatim.go", "document_verdict.go", "document_volume_asset.go", "document_asset_file.go",
	"document_sync_mcp.go", "document_sync_skybits.go", "document_sync_gdocs.go",
	// Memory
	"memory.go", "memory_document_acl.go", "memory_document_filter.go", "memory_documents_scope.go", "memory_document_rows.go", "memory_key_rules.go", "memory_placement.go", "memory_recall_traces.go", "memory_recall_turns.go", "memory_rerank.go", "memory_restore.go", "memory_source_span.go", "memory_sql_api.go", "memory_sql_doc_guard.go", "memory_sql_wire.go", "memory_untrusted.go",
	// History
	"history.go", "history_content_search.go", "history_page.go", "history_window.go",
	// Decision
	"decision.go",
	// Calc
	"calc.go",
	// Path, Channel, Context, Agent, Skill
	"pathtool.go", "pathtool_listing.go", "pathtool_taxonomies.go", "channel.go", "channel_workspace.go", "context.go", "context_capabilities.go", "context_evict.go", "context_guide.go", "context_identity.go", "context_self_deprecations.go", "context_wait.go", "agent.go", "skill.go",
	// Identity
	"identity.go", "identity_profile.go",
}

// unclassifiedFailures finds, in one file, every failure built without a
// category: a call to errResult, and a Result literal that sets IsError: true
// but no Error.
func unclassifiedFailures(t *testing.T, fset *token.FileSet, f *ast.File) []string {
	t.Helper()
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "errResult" {
				out = append(out, fset.Position(x.Pos()).String()+": errResult")
			}
		case *ast.CompositeLit:
			if !isResultType(x.Type) {
				return true
			}
			var isErr, hasError bool
			for _, el := range x.Elts {
				kv, ok := el.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, _ := kv.Key.(*ast.Ident)
				if key == nil {
					continue
				}
				switch key.Name {
				case "IsError":
					if v, ok := kv.Value.(*ast.Ident); ok && v.Name == "true" {
						isErr = true
					}
				case "Error":
					hasError = true
				}
			}
			if isErr && !hasError {
				out = append(out, fset.Position(x.Pos()).String()+": Result{IsError: true} without Error")
			}
		}
		return true
	})
	return out
}

func isResultType(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.SelectorExpr:
		pkg, _ := x.X.(*ast.Ident)
		return pkg != nil && pkg.Name == "tools" && x.Sel.Name == "Result"
	case *ast.Ident:
		return x.Name == "Result"
	}
	return false
}

// Every failure these tools return carries a category, so the model reads what
// KIND of failure it hit — fix the input, take another path, ask for a grant,
// or try again — instead of a bare message. The helpers in errkinds.go make
// that decision at the call site; an errResult here is a failure nobody
// classified.
func TestClassifiedTools_EveryFailureCarriesACategory(t *testing.T) {
	fset := token.NewFileSet()
	var bad []string
	for _, name := range classifiedToolFiles {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		bad = append(bad, unclassifiedFailures(t, fset, f)...)
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Errorf("unclassified failure: %s — use errValidation / errNotFound / errBusiness / errPermission / errTransient / errFrom", b)
	}
}

// The list above names real files, so a rename cannot silently drop one from
// the check; and every file of a listed tool is on it, so a new file cannot
// slip in unclassified.
func TestClassifiedTools_TheFileListIsComplete(t *testing.T) {
	listed := map[string]bool{}
	for _, name := range classifiedToolFiles {
		if _, err := os.Stat(name); err != nil {
			t.Errorf("listed file %s does not exist", name)
		}
		listed[name] = true
	}
	// Other tools that share a prefix with a classified one.
	notThisTool := map[string]bool{"documentsourcedef.go": true, "memorybackenddef.go": true, "agentdef.go": true, "skilldef.go": true}
	for _, pat := range []string{"document*.go", "memory*.go", "history*.go", "context*.go"} {
		matches, _ := filepath.Glob(pat)
		for _, m := range matches {
			if strings.HasSuffix(m, "_test.go") || notThisTool[m] {
				continue
			}
			if !listed[m] {
				t.Errorf("%s belongs to a classified tool but is not in classifiedToolFiles", m)
			}
		}
	}
}

// The helpers carry what they say: the category, retryability, and the next
// step; and errFrom takes its category from the error's TYPE, leaving an
// unknown one unclassified rather than guessing.
func TestErrkinds_CarryTheirCategory(t *testing.T) {
	for _, c := range []struct {
		res       tools.Result
		cat       tools.ErrorCategory
		retryable bool
	}{
		{errValidation("bad", "fix it"), tools.CategoryValidation, false},
		{errNotFound("no such document", "list them first"), tools.CategoryValidation, false},
		{errBusiness("quota", "store less"), tools.CategoryBusiness, false},
		{errPermission("scope not granted", "use user"), tools.CategoryPermission, false},
		{errTransient("lock held", "try again"), tools.CategoryTransient, true},
	} {
		if !c.res.IsError || c.res.Error == nil || c.res.Error.Category != c.cat || c.res.Error.Retryable != c.retryable || c.res.Error.Description == "" {
			t.Errorf("%q: %+v", c.res.Text, c.res.Error)
		}
	}

	quota := errFrom("memory set: quota", fmt.Errorf("set: %w", store.ErrMemoryQuotaExceeded))
	if quota.Error == nil || quota.Error.Category != tools.CategoryBusiness || quota.Text != "memory set: quota" {
		t.Errorf("errFrom(quota) = %+v", quota)
	}
	if unknown := errFrom("boom", errors.New("boom")); !unknown.IsError || unknown.Error != nil {
		t.Errorf("errFrom(unknown) classified a type it does not know: %+v", unknown.Error)
	}
}
