package storetest

import (
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// PromoterBackfillCase is a schedule or webhook that was active before its
// pointer recorded a promoter: its stored definition, and the holder the
// upgrade must record. Both engines run the same cases, so their SQL agrees.
type PromoterBackfillCase struct {
	Name       string
	Definition string
	Want       store.DefPromoter
}

// PromoterBackfillCases are the cases, in tenant acme.
func PromoterBackfillCases() []PromoterBackfillCase {
	ref := func(subject, class string) *authz.SubjectRef {
		return &authz.SubjectRef{TenantID: "acme", Subject: subject, TokenDefID: "def_" + subject, Class: class}
	}
	body := func(subject, class string) string {
		return `{"agent":"a","acl_owner":{"tenant_id":"acme","subject":"` + subject + `","token_def_id":"def_` + subject + `","class":"` + class + `"}}`
	}
	operator := func(subject, class string) PromoterBackfillCase {
		return PromoterBackfillCase{Name: "by-" + class, Definition: body(subject, class), Want: store.DefPromoter{Subject: ref(subject, class), Class: store.DefPromoterOperator}}
	}
	member := func(name, subject, class string) PromoterBackfillCase {
		return PromoterBackfillCase{Name: name, Definition: body(subject, class), Want: store.DefPromoter{Subject: ref(subject, class), Class: store.DefPromoterMember}}
	}
	held := member("held-to", "dev", "member")
	held.Definition = `{"agent":"a","acl_owner":{"tenant_id":"acme","subject":"dev","token_def_id":"def_dev","class":"member","held_to":[{"tenant_id":"acme","subject":"carol","class":"member"}]}}`
	held.Want.Subject.HeldTo = []authz.SubjectRef{{TenantID: "acme", Subject: "carol", Class: "member"}}
	return []PromoterBackfillCase{
		operator("ops", "admin"),
		operator("ops", "tenant"),
		// A token held to the run plane keeps its class before the suffix.
		operator("ops", "tenant+runplane"),
		operator("ops", "admin+runplane:speech"),
		member("by-member", "dev", "member"),
		member("by-isolated", "dev", "isolated"),
		member("by-member-runplane", "dev", "member+runplane:speech,transcription"),
		// A class no rule knows, one that only starts like an operator's
		// included, is never read as the operator's.
		member("by-unknown-class", "dev", "tenantish"),
		held,
		// No author that can be read: the holder stays unknown.
		{Name: "no-author", Definition: `{"agent":"a"}`},
		{Name: "null-author", Definition: `{"agent":"a","acl_owner":null}`},
		{Name: "empty-subject", Definition: body("", "member")},
		{Name: "empty-class", Definition: body("dev", "")},
		{Name: "no-class", Definition: `{"acl_owner":{"tenant_id":"acme","subject":"dev"}}`},
		{Name: "author-is-text", Definition: `{"acl_owner":"dev"}`},
		{Name: "subject-is-a-number", Definition: `{"acl_owner":{"tenant_id":"acme","subject":7,"class":"member"}}`},
	}
}

// CheckPromoterBackfill compares what a pointer reads back with the case.
func CheckPromoterBackfill(t *testing.T, family string, c PromoterBackfillCase, got *store.DefPromoter) {
	t.Helper()
	if got == nil || got.Class != c.Want.Class || !reflect.DeepEqual(got.Subject, c.Want.Subject) {
		t.Errorf("%s %s: holder after the upgrade is %+v, want %+v", family, c.Name, got, c.Want)
	}
}
