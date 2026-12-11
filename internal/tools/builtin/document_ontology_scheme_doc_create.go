package builtin

// document_ontology_scheme_doc_create.go — the operator's helper that gives an empty
// scheme a scheme document (RFC GM P1.5, plan question 3).
//
// By hand, an operator creates a document, finds its id and writes `@document <id>`
// into the scheme entry's body. A mistyped id silently takes the scheme out of force.
// CreateSchemeDocument does the three steps as one call: it creates an empty document
// in the tenant scope, checks it is one a reference may follow (schemeDocProblem), and
// writes the reference through update_chunk, so the plan gate, the lock and the
// peer-binding refusal apply exactly as to a hand edit.
//
// NOT ONE TRANSACTION. The document is created through create_document, which writes
// the SQL Memory scope and the Path tree (the main store): two stores. The entry write
// runs the plan gate, which reads every scope of the tenant outside any transaction (on
// SQLite a scope has one connection). So the two steps cannot share a transaction, and
// a failed entry write is undone by deleting the document it was meant to name: it is
// not referenced yet, so the delete guard lets it go.
//
// ONLY AN EMPTY SCHEME. A scheme with inline concepts, or with any chunk under its
// entry (a pending proposal included), is refused: once @document is written the
// reader skips the chunks under the entry, so they would drop out of the read. Moving
// them is a separate feature.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// The refusal codes CreateSchemeDocument answers with. The operator route maps each to
// its HTTP status.
const (
	SchemeDocCodeInvalid     = "invalid_body"
	SchemeDocCodeForbidden   = "forbidden"
	SchemeDocCodeUnavailable = "ontology_unavailable"
	SchemeDocCodeNotFound    = "scheme_not_found"
	SchemeDocCodeRetired     = "scheme_retired"
	SchemeDocCodeHasDocument = "scheme_has_document"
	SchemeDocCodeNotEmpty    = "scheme_not_empty"
	// SchemeDocCodeCreateRefused: create_document refused the title or path.
	SchemeDocCodeCreateRefused = "document_refused"
	// SchemeDocCodeWriteRefused: the entry write was refused for a reason with no code of
	// its own (a revision conflict, a peer binding); the message carries the tool's text.
	SchemeDocCodeWriteRefused = "entry_write_refused"
	SchemeDocCodePlanRequired = planRequiredCode
	SchemeDocCodePlanStale    = planStaleCode
	SchemeDocCodeEntryLocked  = entryLockedCode
)

// SchemeDocumentRequest asks for a scheme document for an empty scheme.
type SchemeDocumentRequest struct {
	Scheme string
	// Title defaults to "<scheme> concepts"; Path to the ontology document's Path name
	// plus "-schemes/<scheme>".
	Title, Path string
	// PlanFingerprint is passed to the entry write, for a scheme something rests on.
	PlanFingerprint string
}

// SchemeDocumentResult is what was made: the scheme document and the ontology's content
// version after the reference was written.
type SchemeDocumentResult struct {
	Scheme         string `json:"scheme"`
	DocumentID     string `json:"document_id"`
	Path           string `json:"path"`
	ContentVersion string `json:"content_version,omitempty"`
}

// SchemeDocumentError is a refusal of CreateSchemeDocument: a code above, a message, and
// for plan_required / plan_stale the current fingerprint.
type SchemeDocumentError struct {
	Code, Message, Fingerprint string
}

func (e *SchemeDocumentError) Error() string { return e.Code + ": " + e.Message }

func schemeDocErr(code, msg string) error { return &SchemeDocumentError{Code: code, Message: msg} }

// CreateSchemeDocument creates an empty scheme document in the tenant scope and points
// the in-force scheme entry req.Scheme at it. The operator's own off-run call only:
// refused inside a run and to any caller not on the operator plane. A failed entry
// write deletes the new document, so no orphan remains.
func (d *Document) CreateSchemeDocument(ctx context.Context, req SchemeDocumentRequest) (SchemeDocumentResult, error) {
	out := SchemeDocumentResult{Scheme: strings.TrimSpace(req.Scheme)}
	if !tools.IsOperatorPlane(ctx) {
		return out, schemeDocErr(SchemeDocCodeForbidden, "creating a scheme document is the operator's, never a run's")
	}
	if out.Scheme == "" {
		return out, schemeDocErr(SchemeDocCodeInvalid, "scheme is required: the name of an in-force scheme")
	}
	key, _, err := d.ontologyTenantKey(ctx)
	if err != nil {
		return out, schemeDocErr(SchemeDocCodeUnavailable, err.Error())
	}
	read, ok := d.tenantOntologyRead(ctx)
	if !ok {
		return out, schemeDocErr(SchemeDocCodeUnavailable, "the tenant ontology could not be read completely; try again")
	}
	entry, err := d.emptySchemeEntry(ctx, key, read, out.Scheme)
	if err != nil {
		return out, err
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = out.Scheme + " concepts"
	}
	path := strings.TrimSpace(req.Path)
	if path == "" {
		if path, err = d.defaultSchemeDocPath(ctx, key, read.DocumentID, out.Scheme); err != nil {
			return out, err
		}
	}
	docID, named, err := d.createEmptySchemeDoc(ctx, key, read.DocumentID, title, path)
	if err != nil {
		return out, err
	}
	out.DocumentID, out.Path = docID, named
	if err := d.writeSchemeDocReference(ctx, entry, docID, req.PlanFingerprint); err != nil {
		d.dropSchemeDoc(ctx, docID)
		return SchemeDocumentResult{Scheme: out.Scheme}, err
	}
	if after, ok := d.tenantOntologyRead(ctx); ok {
		out.ContentVersion = after.ContentVersion
	}
	slog.InfoContext(ctx, "scheme document created", "scheme", out.Scheme, "document_id", docID, "path", out.Path)
	return out, nil
}

// schemeEntry is the scheme entry chunk as read for the write.
type schemeEntry struct {
	id, body string
	revision int
}

// emptySchemeEntry finds the in-force scheme name in read and checks it may take a
// scheme document: not retired, no @document yet, no concept and no chunk under it.
func (d *Document) emptySchemeEntry(ctx context.Context, key sqlmem.ScopeKey, read OntologyRead, name string) (schemeEntry, error) {
	for _, s := range read.SchemesOutOfForce {
		if s.Name == name {
			return schemeEntry{}, schemeDocErr(SchemeDocCodeHasDocument, "scheme "+strconv.Quote(name)+" already names a scheme document ("+
				s.Document+"), which is out of force; fix or remove that @document first")
		}
	}
	var scheme *memrank.OntologyScheme
	for i := range read.Schemes {
		if read.Schemes[i].Name == name {
			scheme = &read.Schemes[i]
			break
		}
	}
	switch {
	case scheme == nil:
		return schemeEntry{}, schemeDocErr(SchemeDocCodeNotFound, "no scheme "+strconv.Quote(name)+" is in force in the tenant ontology")
	case scheme.EntryStatus == memrank.OntologyStatusRetired:
		return schemeEntry{}, schemeDocErr(SchemeDocCodeRetired, "scheme "+strconv.Quote(name)+" is retired")
	case scheme.Document != "":
		return schemeEntry{}, schemeDocErr(SchemeDocCodeHasDocument, "scheme "+strconv.Quote(name)+" already keeps its concepts in document "+scheme.Document)
	case len(scheme.Concepts) > 0:
		return schemeEntry{}, schemeDocErr(SchemeDocCodeNotEmpty, "scheme "+strconv.Quote(name)+" has "+strconv.Itoa(len(scheme.Concepts))+
			" inline concepts; only an empty scheme is given a scheme document")
	}
	got, err := d.operatorGetChunk(ctx, scheme.ChunkID)
	if err != nil {
		return schemeEntry{}, err
	}
	// The raw body is asked too: the read could have dropped a @document it found
	// malformed, and appending a second one would make the entry ambiguous.
	if schemeDocumentOf(got.Body) != "" {
		return schemeEntry{}, schemeDocErr(SchemeDocCodeHasDocument, "scheme "+strconv.Quote(name)+" already carries @document in its entry")
	}
	res, err := d.query(ctx, key, `SELECT count(*) FROM chunks WHERE chunks.deleted_at IS NULL AND parent_id = ?`, scheme.ChunkID)
	if err != nil {
		return schemeEntry{}, schemeDocErr(SchemeDocCodeUnavailable, "count the chunks under the scheme entry: "+err.Error())
	}
	if n := countValue(res); n > 0 {
		return schemeEntry{}, schemeDocErr(SchemeDocCodeNotEmpty, "scheme "+strconv.Quote(name)+" has "+strconv.Itoa(n)+
			" chunks under its entry (proposals included); the reader would skip them once @document is written")
	}
	return schemeEntry{id: scheme.ChunkID, body: got.Body, revision: got.Revision}, nil
}

// countValue is a count(*) result's value, 0 when the result is empty.
func countValue(res *sqlmem.QueryResult) int {
	if res == nil || len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return 0
	}
	return asInt(res.Rows[0][0])
}

type operatorChunk struct {
	Body     string `json:"body"`
	Revision int    `json:"revision"`
}

// operatorGetChunk reads a tenant chunk's body and revision through get_chunk.
func (d *Document) operatorGetChunk(ctx context.Context, id string) (operatorChunk, error) {
	var c operatorChunk
	req, _ := json.Marshal(map[string]any{"op": "get_chunk", "scope": "tenant", "id": id})
	res, err := d.Execute(ctx, req)
	if err == nil && res.IsError {
		err = errors.New(res.Text)
	}
	if err == nil {
		err = json.Unmarshal([]byte(res.Text), &c)
	}
	if err != nil {
		return c, schemeDocErr(SchemeDocCodeUnavailable, "read the scheme entry: "+err.Error())
	}
	return c, nil
}

// defaultSchemeDocPath is the ontology document's Path name plus "-schemes/<slug>": the
// scheme documents sit beside the ontology, one folder for all of them. The name is the
// reserved /memory/ontology while the document holds it, else (the operator renamed it)
// its first name in sort order.
func (d *Document) defaultSchemeDocPath(ctx context.Context, key sqlmem.ScopeKey, main, scheme string) (string, error) {
	slug := placeholderSlug(scheme)
	if slug == "" {
		return "", schemeDocErr(SchemeDocCodeInvalid, "scheme "+strconv.Quote(scheme)+" makes no Path name; pass path")
	}
	names, err := d.namesOfDocuments(ctx, key, []string{main})
	if err != nil {
		return "", schemeDocErr(SchemeDocCodeUnavailable, "read the ontology document's Path name: "+err.Error())
	}
	base := memrank.OntologyPath
	if ns := append([]string(nil), names[main]...); len(ns) > 0 && !contains(ns, memrank.OntologyPath) {
		sort.Strings(ns)
		base = ns[0]
	}
	return strings.TrimRight(base, "/") + "-schemes/" + slug, nil
}

// createEmptySchemeDoc creates the document and checks a reference may follow it; one
// that may not is deleted again.
func (d *Document) createEmptySchemeDoc(ctx context.Context, key sqlmem.ScopeKey, main, title, path string) (id, named string, err error) {
	req, _ := json.Marshal(map[string]any{"op": "create_document", "scope": "tenant", "title": title, "path": path})
	res, err := d.Execute(ctx, req)
	if err != nil {
		return "", "", schemeDocErr(SchemeDocCodeUnavailable, "create the scheme document: "+err.Error())
	}
	if res.IsError {
		return "", "", schemeDocErr(SchemeDocCodeCreateRefused, res.Text)
	}
	var created struct {
		DocumentID string `json:"document_id"`
		Path       string `json:"path"`
	}
	if err := json.Unmarshal([]byte(res.Text), &created); err != nil || created.DocumentID == "" {
		return "", "", schemeDocErr(SchemeDocCodeUnavailable, "create the scheme document: no document id in the answer")
	}
	if created.Path == "" {
		created.Path = path
	}
	problem, err := d.schemeDocProblem(ctx, key, main, created.DocumentID)
	if err == nil && problem != "" {
		err = schemeDocErr(SchemeDocCodeCreateRefused, "the new document "+problem)
	}
	if err != nil {
		d.dropSchemeDoc(ctx, created.DocumentID)
		var sde *SchemeDocumentError
		if !errors.As(err, &sde) {
			err = schemeDocErr(SchemeDocCodeUnavailable, "check the new document: "+err.Error())
		}
		return "", "", err
	}
	return created.DocumentID, created.Path, nil
}

// writeSchemeDocReference appends `@document <docID>` to the entry's body through
// update_chunk, conditional on the revision read: the plan gate, the lock, the
// peer-binding refusal and the revision check all apply as to an operator's hand edit.
func (d *Document) writeSchemeDocReference(ctx context.Context, e schemeEntry, docID, fingerprint string) error {
	body := strings.TrimRight(e.body, "\n")
	if body != "" {
		body += "\n"
	}
	body += "@document " + docID + "\n"
	in := map[string]any{"op": "update_chunk", "scope": "tenant", "id": e.id, "body": body, "revision": e.revision}
	if fp := strings.TrimSpace(fingerprint); fp != "" {
		in["plan_fingerprint"] = fp
	}
	req, _ := json.Marshal(in)
	res, err := d.Execute(ctx, req)
	if err != nil {
		return schemeDocErr(SchemeDocCodeUnavailable, "write @document into the scheme entry: "+err.Error())
	}
	if !res.IsError {
		return nil
	}
	if code, ok := OntologyPlanRefusalCode(res.Text, res.Error); ok {
		var b ontologyPlanRefusalBody
		_ = json.Unmarshal([]byte(res.Text), &b)
		return &SchemeDocumentError{Code: code, Message: b.Error, Fingerprint: b.Fingerprint}
	}
	if strings.Contains(res.Text, entryLockedCode+":") {
		return schemeDocErr(SchemeDocCodeEntryLocked, res.Text)
	}
	return schemeDocErr(SchemeDocCodeWriteRefused, res.Text)
}

// dropSchemeDoc deletes a scheme document this call created and could not reference.
// Detached from the caller's cancellation: a client that hung up must not leave the
// orphan the delete exists to remove. A failed delete is logged with the id, so an
// operator can find it; the original refusal is what the caller is answered.
func (d *Document) dropSchemeDoc(ctx context.Context, docID string) {
	req, _ := json.Marshal(map[string]any{"op": "delete_document", "scope": "tenant", "id": docID})
	res, err := d.Execute(withHardRemoval(context.WithoutCancel(ctx)), req)
	if err == nil && res.IsError {
		err = errors.New(res.Text)
	}
	if err != nil {
		slog.ErrorContext(ctx, "scheme document left behind: delete after a failed reference write failed",
			"document_id", docID, "err", err)
	}
}
