package sqlshared

import (
	"regexp"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// deploymentWideTables are the tables a subject trace may read without a
// tenant. They have no tenant column, and only an admin is given their counts
// (erasure.Service.deploymentNotes). Add one only for a table that has none.
var deploymentWideTables = []string{
	"auth_guard_alarms", // the sign-in guard's alarms, about the deployment's gates
	"snapshots",         // whole-instance snapshots
}

// A condition that names no tenant would count, or change, another tenant's
// rows for whoever runs an erasure in this one. Every alternative of a
// condition has to name it: one that does not opens the whole table.
func TestSubjectTraces_EveryConditionNamesTheTenant(t *testing.T) {
	tenant := regexp.MustCompile(`(^|[ (])tenant_id = \{t\}( |\)|$)`)
	or := regexp.MustCompile(` OR `)
	group := regexp.MustCompile(`\([^()]*\)`)
	// names folds each innermost group to T (names the tenant) or F, so an OR
	// inside a NOT or beside an AND is read with its own precedence.
	var names func(cond string) bool
	names = func(cond string) bool {
		for {
			loc := group.FindStringIndex(cond)
			if loc == nil {
				break
			}
			v := " F "
			if names(cond[loc[0]+1 : loc[1]-1]) {
				v = " T "
			}
			if before := cond[:loc[0]]; regexp.MustCompile(`NOT( IN)? *$`).MatchString(before) {
				v = " F "
			}
			cond = cond[:loc[0]] + v + cond[loc[1]:]
		}
		for _, alt := range or.Split(cond, -1) {
			if !tenant.MatchString(alt) && !regexp.MustCompile(`(^| )T( |$)`).MatchString(alt) {
				return false
			}
		}
		return true
	}
	for cond, want := range map[string]bool{
		"tenant_id = {t} AND a = {s}": true, "a = {s}": false, "tenant_id = {t} OR a = {s}": false,
		"NOT (tenant_id = {t})": false, "x IN (SELECT id FROM y WHERE tenant_id = {t})": true,
		"created_by_tenant = {t} AND a = {s}": false, "tenant_id = {t} AND (a = {s} OR b = {s})": true,
	} {
		if names(cond) != want {
			t.Fatalf("the check reads %q as %v", cond, !want)
		}
	}
	scoped := append(append(subjectTraceDeletes(), subjectTraceClears()...), subjectTraceKeeps()...)
	if len(scoped) < 40 {
		t.Fatalf("%d entries were checked", len(scoped))
	}
	for _, e := range scoped {
		if !names(e.where) {
			t.Errorf("%s (%s): the condition %q does not confine it to the tenant", e.table, e.family, e.where)
		}
		if slices.Contains(store.SubjectTraceDeploymentFamilies(), e.family) {
			t.Errorf("%s: %s is a deployment-wide family", e.table, e.family)
		}
	}
	for _, e := range subjectTraceDeployment() {
		if !slices.Contains(deploymentWideTables, e.table) {
			t.Errorf("%s is counted without a tenant and is not a known deployment-wide table", e.table)
		}
		if !slices.Contains(store.SubjectTraceDeploymentFamilies(), e.family) || e.set != "" {
			t.Errorf("%s: %s has to be a deployment-wide family that is only counted", e.table, e.family)
		}
	}
}
