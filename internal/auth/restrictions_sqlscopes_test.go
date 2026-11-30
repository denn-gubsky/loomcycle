package auth

import (
	"reflect"
	"testing"
)

func TestRestrictionsSqlScopes_AppTokenDefaultsToNone(t *testing.T) {
	var none Restrictions
	if none.SqlScopeAllowed("panel", "tenant") || none.SqlScopeAllowed("panel", "user") {
		t.Fatal("an app token with no sql_scopes reached SQL")
	}
	if !none.SqlScopeAllowed("", "tenant") {
		t.Fatal("a personal token with no sql_scopes was refused")
	}
	listed := Restrictions{SqlScopes: []string{"tenant"}}
	if !listed.SqlScopeAllowed("panel", "tenant") || listed.SqlScopeAllowed("panel", "user") || listed.SqlScopeAllowed("", "user") {
		t.Fatal("sql_scopes did not cap to the listed scopes")
	}
}

func TestRestrictionsSqlScopes_ValidatedAndRoundTripped(t *testing.T) {
	for _, bad := range [][]string{{"agent"}, {"run"}, {"tenant", "tenant"}} {
		if err := (Restrictions{SqlScopes: bad}).Validate(false); err == nil {
			t.Errorf("sql_scopes %v accepted", bad)
		}
	}
	r := Restrictions{SqlScopes: []string{"user", "tenant"}}
	if r.IsZero() {
		t.Fatal("a record with sql_scopes reads as unrestricted")
	}
	s, err := MarshalRestrictions(r)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseRestrictions(s)
	if err != nil || !reflect.DeepEqual(back.SqlScopes, r.SqlScopes) {
		t.Fatalf("round trip: %v %v", back, err)
	}
	if _, err := ParseRestrictions(`{"sql_scopes":["global"]}`); err == nil {
		t.Fatal("a stored unknown sql scope was read")
	}
}

func TestRestrictionsSqlScopes_WithinIntersectsTheMinters(t *testing.T) {
	minter := Restrictions{SqlScopes: []string{"user"}}
	got, err := (Restrictions{}).Within(minter)
	if err != nil || !reflect.DeepEqual(got.SqlScopes, []string{"user"}) {
		t.Fatalf("unrestricted within a capped minter = %v %v, want [user]", got.SqlScopes, err)
	}
	got, err = (Restrictions{SqlScopes: []string{"user", "tenant"}}).Within(minter)
	if err != nil || !reflect.DeepEqual(got.SqlScopes, []string{"user"}) {
		t.Fatalf("intersection = %v %v, want [user]", got.SqlScopes, err)
	}
	if _, err := (Restrictions{SqlScopes: []string{"tenant"}}).Within(minter); err == nil {
		t.Fatal("an empty intersection (which would read as unrestricted) was accepted")
	}
}
