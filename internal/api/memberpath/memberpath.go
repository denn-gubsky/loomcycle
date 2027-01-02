// Package memberpath is the member path (RFC CB) shared by the transports:
// which tenant surfaces a NON-ISOLATED principal without substrate:tenant (a
// "tenant member") may reach, and which stay the tenant operator's.
//
// It exists so the HTTP route gate and the gRPC RPC gate answer that question
// from one source. The operator-only list (CarvedOut) is written once, in HTTP
// route terms, and the gRPC gate reaches it through each RPC's HTTP twin
// (Twins) rather than through a second hand-written list of RPC names — a list
// that would drift from the routes the first time someone carved out a new
// one.
//
// What this package does not decide: whether the caller is a member at all
// (auth.IsIsolated, read by the caller), the scope each transport requires of a
// route or an RPC (authz.HTTPRoute / authz.GRPCRoute), and the per-handler
// confinement a member is held to once admitted (tenant, own subject).
package memberpath

import (
	"net/http"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// Route reports whether the member path admits a request to a surface whose
// required scope is required: it opens exactly the substrate:tenant surfaces,
// minus the operator-control carve-outs. A surface at substrate:admin
// (cross-tenant enumeration, runtime admin, token minting) is not opened —
// a member is not an operator of anything.
func Route(required, method, path string) bool {
	return required == auth.ScopeTenant && !CarvedOut(method, path)
}

// CarvedOut lists the substrate:tenant routes that STAY operator-only (require
// a real substrate:tenant token) even for a non-isolated member — the operator
// CONTROLS, not member data (RFC CB §Scope). Opening these to a member would be
// a privilege / cost-control / destruction hazard:
//   - user create + roster mutation + user-token minting (/v1/_users*) — escalation
//   - per-subject erasure (/v1/_erasure) — destructive
//   - token minting (/v1/_operatortokendef), open to a tenant operator only
//     for its own scrape tokens — escalation
//   - budget WRITES (PUT/DELETE /v1/_limits) — cost-control bypass (GET stays open)
//   - walk group WRITES (PUT/DELETE /v1/_walk_groups) — likewise
//   - the memory maintenance sweeps (IsMemoryMaintenancePath) — bulk rewrites and
//     embedder/model spend
//   - the document maintenance passes (IsDocumentMaintenancePath) — likewise
//   - the audit chain export (/v1/_audit) — the tenant's record of who did what
func CarvedOut(method, path string) bool {
	switch {
	case path == "/v1/_users" && method == http.MethodPost:
		return true
	case strings.HasPrefix(path, "/v1/_users/"):
		return true
	// The password gate's invites, resets and logins hand out access to the
	// tenant: the operator's, like minting a user's token.
	case strings.HasPrefix(path, "/v1/_authgate/"):
		return true
	case path == "/v1/_erasure":
		return true
	case path == "/v1/_operatortokendef":
		return true
	// RFC FY Part B: confirming the ontology, adopting a standard type into it and
	// ruling on a proposal (/proposals takes accept|reject, it files nothing)
	// decide the tenant's vocabulary: the operator's. A member proposes through
	// the Document tool (propose_entity, propose_subject) and reads GET
	// /v1/_ontology.
	case path == "/v1/_ontology" && method == http.MethodPost:
		return true
	case path == "/v1/_ontology/adopt" || path == "/v1/_ontology/proposals":
		return true
	// Folding one ontology subject into another re-points every statement about
	// it, tenant-wide: the operator's decision.
	case path == "/v1/_ontology/subjects/merge":
		return true
	// Binding a subject to a user decides which subject erasing that user finds
	// and unbinds: the operator's decision.
	case path == "/v1/_ontology/subjects/principal":
		return true
	// A plan of ontology changes counts what rests on an entry across every
	// scope of the tenant, other users' included (RFC GQ 7): the operator's.
	case path == "/v1/_ontology/plan":
		return true
	// Releases keep the ontology's text after an edit or an erasure removed it
	// (RFC GQ P3.4): the operator's to read.
	case path == "/v1/_ontology/releases" || strings.HasPrefix(path, "/v1/_ontology/releases/"):
		return true
	// Rolling the ontology back to a release rewrites the tenant's vocabulary (RFC GQ
	// P5.7): the operator's decision, as ruling on a proposal is.
	case path == "/v1/_ontology/rollback":
		return true
	// Giving a scheme a scheme document rewrites its entry in the ontology (RFC GM
	// P1.5): the operator's, as adopting a type is.
	case path == "/v1/_ontology/schemes/document":
		return true
	// Moving a scheme's concepts between documents (RFC GM P1.5 PR7) is the operator's
	// structural write, as a rollback is.
	case path == "/v1/_ontology/schemes/move":
		return true
	// Placing documents under a scheme's concepts, or taking them off (RFC HU P3), is the
	// operator's ruling on the tenant's documents, as accepting a proposal is.
	case path == "/v1/_ontology/placements":
		return true
	// The rename and re-tag job rewrites stored rows in every scope of the tenant (RFC
	// GQ P5.6): reading where it is and giving it a slice are the operator's.
	case path == "/v1/_ontology/job" || strings.HasPrefix(path, "/v1/_ontology/job/"):
		return true
	// Refitting a lens's map of the documents rewrites the tenant's map (RFC HU P6):
	// the operator's to ask for, as the projection pass is.
	case path == "/v1/_ontology/lenses/refit":
		return true
	case path == "/v1/_limits" && (method == http.MethodPut || method == http.MethodDelete):
		return true
	// RFC JR: how many walks a group runs at once is the operator's, like a budget.
	case path == "/v1/_walk_groups" && method != http.MethodGet:
		return true
	// RFC EY: who may do what is the operator's to write and to read; a
	// member learns its own reach from /v1/_me and /v1/_authz/explain.
	case IsACLManagementPath(path):
		return true
	// RFC FL: an app client decides where people's sign-in codes go — the
	// operator's to register, never a member's.
	case path == "/v1/_clientdef" || path == "/v1/_clientdef/names":
		return true
	// RFC GW P4: an egress route decides where a tenant's workspaces may send
	// data, with which of its credentials — the operator's, never a member's.
	case path == "/v1/_egressroutedef":
		return true
	// RFC HM Amendment 4 §A4.9: a tenant's stored design is its brand for every
	// agent of the tenant; writing it is the operator's (or a granted run's),
	// never a member's.
	case path == "/v1/_designsystemdef":
		return true
	// RFC HM Amendment 5 §A5.1 (D25): a font is a parser input the core
	// takes only from the tenant's operators, never a member.
	case path == "/v1/_fontdef":
		return true
	// RFC HX D3: an outbound webhook says where a stored credential is
	// sent — the operator's call, never a member's.
	case path == "/v1/_outboundwebhookdef":
		return true
	// Switching storage back on for a no-trace agent is the operator's call:
	// a member who could do it could read what its colleagues' runs said.
	// Reading the list stays operator-only too; it names what is being
	// debugged.
	case path == "/v1/_retention/overrides":
		return true
	// Where a tenant's traces are sent, and with which of its credentials, is
	// the operator's decision; reading it names the tenant's collector.
	case path == "/v1/_telemetry" || path == "/v1/_telemetry:test":
		return true
	// Which provider a tenant's text goes to, and what it costs, is its
	// operator's decision. A member reads the outcome at /v1/_routing.
	case path == "/v1/_model_config" || strings.HasPrefix(path, "/v1/_model_config/") || strings.HasPrefix(path, "/v1/_model_config:"):
		return true
	// RFC CD Part C — the memory/document CHANGE FEED is substrate:tenant-only,
	// NOT member-accessible (locked decision): the feed exposes the tenant's
	// write pattern (a metadata side-channel) and is operator observability, not
	// member data. Both the /v1/_memory/ prefix (ScopeTenant) and the
	// /v1/_document/changes route (ScopeTenant in the route table) would
	// otherwise be member-accessible; carve them out so a non-isolated member is
	// refused.
	case path == "/v1/_memory/changes" || path == "/v1/_document/changes":
		return true
	// The memory maintenance sweeps rewrite a whole scope's rows — re-embed,
	// backfill, purge, collapse, re-home — and several spend the operator's
	// embedder or model budget per row. Each is an operator's decision, as the
	// handlers' dry-run defaults and tenant checks assume; a member reaches its
	// memory through the key routes and the search, not these.
	case IsMemoryMaintenancePath(path):
		return true
	// The document maintenance passes re-embed a scope's chunks, generate units
	// with a model call per chunk, or describe images with a vision call per
	// image: the operator's, as the memory sweeps are. Their route gate is
	// substrate:tenant (a tenant operator runs them on its own tenant), so this
	// carve-out is what keeps a member off them. The projection is not listed:
	// without a refit a member may run it (RFC FY D7), and its handler refuses a
	// member's refit.
	case IsDocumentMaintenancePath(path):
		return true
	// Crypto with the tenant's keys: a member who could decrypt with them could
	// read whatever the tenant sealed, and sign as the tenant. Operators only.
	case path == "/v1/_crypto":
		return true
	// RFC FZ Part E: the audit chain records who signed in, minted, ruled and
	// changed rules across the tenant — the operator's record, not a member's.
	case path == "/v1/_audit":
		return true
	}
	return false
}

// IsMemoryMaintenancePath matches the memory maintenance sweeps.
func IsMemoryMaintenancePath(path string) bool {
	switch path {
	case "/v1/_memory/reembed", "/v1/_memory/backfill_embeddings", "/v1/_memory/backfill_traces",
		"/v1/_memory/purge_stale_embeddings", "/v1/_memory/collapse_facts", "/v1/_memory/home_facts":
		return true
	}
	return false
}

// IsDocumentMaintenancePath matches the document maintenance passes an operator
// runs over a whole scope.
func IsDocumentMaintenancePath(path string) bool {
	switch path {
	case "/v1/_document/reindex", "/v1/_document/derive_units", "/v1/_document/describe_images":
		return true
	}
	return false
}

// IsACLManagementPath matches the RFC EY management routes: groups, ACL rule
// lists and bindings.
func IsACLManagementPath(path string) bool {
	for _, fam := range []string{"/v1/_groups", "/v1/_acldef", "/v1/_aclbinding"} {
		if path == fam || strings.HasPrefix(path, fam+"/") {
			return true
		}
	}
	return false
}
