package http

// ontology_signals_view.go — the signals GET /v1/_ontology carries (RFC GQ P6.8): what
// the tenant's corpus uses and the ontology does not declare, for the Ontology page's
// Health tab and its proposal cards.
//
// ONE COUNT. The route runs Document op=ontology_signals itself, unchanged, under the
// same operator context the page's other reads use, so the console and an agent read
// the same numbers. The op decides who may read them: it refuses a member (the counts
// cover every user's scope), and the route then carries no signals at all.
//
// NAMES ONLY OTHER SCOPES USE ARE NOT SHOWN. The op lists a type or a relation kind
// stored only in user and agent scopes (tenant_scope 0) by name. Those scopes are
// their owners' (owner ruling, RFC GQ P6.6: kb/ontologist never proposes such a
// name), and a tenant operator is not assumed to read them, so the route keeps only
// their counts. A type name in a kind's ends is shown when the tenant scope uses it, a
// class declares it, or the runtime owns it; a pair naming any other type is left out
// and counted. Counts already cover those scopes in the op's answer and stay as given.
//
// THE MAINTAIN SIGNALS ARE ASKED FOR (RFC GQ P7.13). `?signals=all` asks the op for its
// four opt-in lists too (recurring_subjects, undeclared_fields, near_duplicates,
// unused_entries), for the Health tab, which loads them on demand: unused_entries walks a
// plan per entry, too dear for every page load. A plain GET asks exactly what it asked
// before, so its answer and its cost are unchanged. The four lists need no filtering
// here: they carry the chunk ids, names and counts of the ontology's own entries, and
// the field names and subject document ids of the TENANT scope alone (the op reads no
// other scope for them), never a title, body or field value.

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/url"
	"strings"

	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// ontologySignalsView is the op's answer with the names only other scopes use taken
// out, and Private counting what was taken.
type ontologySignalsView struct {
	builtin.OntologySignals
	Private ontologySignalsPrivate `json:"private"`
}

// ontologySignalsPrivate counts what the view leaves out by name.
type ontologySignalsPrivate struct {
	// Types and TypeRows: undeclared types (one per population) only other scopes use.
	Types    int `json:"types"`
	TypeRows int `json:"type_rows"`
	// Kinds and KindStatements: undeclared relation kinds only other scopes use.
	Kinds          int `json:"kinds"`
	KindStatements int `json:"kind_statements"`
	// Ends: pairs of end types, of a listed kind or of an invalid_ends group, that
	// name such a type.
	Ends int `json:"ends"`
}

// ontologyMaintainSignals is what `?signals=all` asks the op for, in the op's order.
var ontologyMaintainSignals = []string{"recurring_subjects", "undeclared_fields", "near_duplicates", "unused_entries"}

// ontologySignalsParam reads GET /v1/_ontology's `signals`: absent asks for the default
// lists (nil), `all` for the four maintain signals as well. ok is false for any other
// value, an empty or repeated one included, which the route refuses rather than
// ignores: a typo would otherwise read as "no maintain signals" with no hint why.
func ontologySignalsParam(q url.Values) (want []string, ok bool) {
	if !q.Has("signals") {
		return nil, true
	}
	if len(q["signals"]) != 1 || q.Get("signals") != "all" {
		return nil, false
	}
	return ontologyMaintainSignals, true
}

// ontologySignals reads the op for the tenant dctx names, with the opt-in lists want
// names (nil: the default answer, asked exactly as before P7.13). nil when the op
// refuses the caller or fails: the rest of the page does not depend on it.
func (s *Server) ontologySignals(ctx context.Context, tenant string, resp ontologyResponse, want []string) *ontologySignalsView {
	if s.store == nil || s.sqlMem == nil || !resp.Provisioned {
		return nil
	}
	dctx := s.ontologyDocCtx(ctx, memInject{Tenant: tenant})
	args := map[string]any{"op": "ontology_signals", "scope": "tenant"}
	if len(want) > 0 {
		args["signals"] = want
	}
	b, _ := json.Marshal(args)
	res, err := s.ontologyDocument().Execute(dctx, b)
	if err != nil {
		slog.WarnContext(ctx, "ontology: signals read failed", "tenant", tenant, "err", err)
		return nil
	}
	if res.IsError {
		// A member is refused by design; anything else is the op's own answer.
		slog.DebugContext(ctx, "ontology: signals not read", "tenant", tenant, "reason", res.Text)
		return nil
	}
	var sig builtin.OntologySignals
	if err := json.Unmarshal([]byte(res.Text), &sig); err != nil {
		slog.WarnContext(ctx, "ontology: signals answer undecodable", "tenant", tenant, "err", err)
		return nil
	}
	declared := map[string]bool{}
	for _, c := range meminject.EffectiveClasses(resp.Terms, resp.Confirmed) {
		declared[strings.ToLower(c.Name)] = true
	}
	view := ontologySignalsViewOf(sig, func(t string) bool { return declared[strings.ToLower(strings.TrimSpace(t))] })
	return &view
}

// ontologySignalsViewOf builds the view. declared reports a type a class in force
// declares. in is not modified.
func ontologySignalsViewOf(in builtin.OntologySignals, declared func(string) bool) ontologySignalsView {
	out := ontologySignalsView{OntologySignals: in}
	tenantTypes := map[string]bool{}
	for _, t := range in.UndeclaredTypes {
		if t.TenantScope > 0 {
			tenantTypes[strings.ToLower(strings.TrimSpace(t.Type))] = true
		}
	}
	shown := func(t string) bool {
		k := strings.ToLower(strings.TrimSpace(t))
		return k == "" || tenantTypes[k] || declared(t) ||
			meminject.IsReservedStructuralType(t) || meminject.IsOperationalDocumentType(t)
	}

	out.UndeclaredTypes = make([]builtin.UndeclaredTypeSignal, 0, len(in.UndeclaredTypes))
	for _, t := range in.UndeclaredTypes {
		if !tenantTypes[strings.ToLower(strings.TrimSpace(t.Type))] {
			out.Private.Types++
			out.Private.TypeRows += t.N
			continue
		}
		out.UndeclaredTypes = append(out.UndeclaredTypes, t)
	}

	out.UndeclaredKinds = make([]builtin.UndeclaredKindSignal, 0, len(in.UndeclaredKinds))
	for _, k := range in.UndeclaredKinds {
		if k.TenantScope == 0 {
			out.Private.Kinds++
			out.Private.KindStatements += k.N
			continue
		}
		ends := make([]builtin.SignalEnds, 0, len(k.Ends))
		for _, e := range k.Ends {
			if shown(e.From) && shown(e.To) {
				ends = append(ends, e)
			} else {
				out.Private.Ends++
			}
		}
		k.Ends = ends // k is a copy; its map is shared but never written
		out.UndeclaredKinds = append(out.UndeclaredKinds, k)
	}

	out.InvalidEnds = make([]builtin.InvalidEndsSignal, 0, len(in.InvalidEnds))
	for _, e := range in.InvalidEnds {
		if shown(e.From) && shown(e.To) {
			out.InvalidEnds = append(out.InvalidEnds, e)
		} else {
			out.Private.Ends++
		}
	}
	return out
}
