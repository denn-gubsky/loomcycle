package builtin

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// TestDocACL_SchemeDocumentReadsUnderTheOntologyRule: a scheme document is read under
// the ontology's names, not its own (owner ruling Q1): a reader the ontology is hidden
// from cannot read its concepts by addressing the scheme document.
func TestDocACL_SchemeDocumentReadsUnderTheOntologyRule(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	denyOntology := tenantDocCtx(e.base, aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"read"},
		Resources: []string{"document:tenant:/memory/**"}}))
	_, r := e.do(t, denyOntology, `{"op":"get_document","scope":"tenant","id":"`+e.schemeDoc+`"}`)
	refusedByACL(t, "get_document of the scheme document with the ontology denied", r)
	_, r = e.do(t, denyOntology, `{"op":"get_chunk","scope":"tenant","id":"`+e.concept+`"}`)
	refusedByACL(t, "get_chunk of a concept with the ontology denied", r)
	_, r = e.do(t, denyOntology, `{"op":"get_document","scope":"tenant","id":"`+e.other+`"}`)
	allowed(t, "get_document of an ordinary document", r)

	// Its own name no longer decides: a deny there does not hide it.
	denyOwnName := tenantDocCtx(e.base, aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"read"},
		Resources: []string{"document:tenant:/kb/schemes/**"}}))
	_, r = e.do(t, denyOwnName, `{"op":"get_document","scope":"tenant","id":"`+e.schemeDoc+`"}`)
	allowed(t, "get_document of the scheme document under a deny on its own name", r)
}
