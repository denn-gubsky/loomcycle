package storetest

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC JE contract: the deployment-wide reads of the rows that depend on
// LOOMCYCLE_SECRET_KEY.

// sealedText is a sealed envelope's JSON as a writer stores it. The store
// treats it as opaque, so the values are placeholders.
func sealedText(keyID, ct string) string {
	return `{"key_id":"` + keyID + `","nonce":"bm9uY2U=","ciphertext":"` + ct + `"}`
}

func testUserTOTPSealedListReadsEveryTenant(t *testing.T, s store.Store) {
	ctx := context.Background()
	want := []store.TOTPSealedRow{
		{TenantID: "", Subject: "zoe", Sealed: sealedText("k1", "YQ==")},
		{TenantID: "acme", Subject: "alice", Sealed: sealedText("k1", "Yg==")},
		{TenantID: "globex", Subject: "alice", Sealed: sealedText("k2", "Yw==")},
	}
	for _, r := range want {
		if err := s.UserTOTPPut(ctx, store.UserTOTPRow{TenantID: r.TenantID, Subject: r.Subject, Sealed: r.Sealed, CreatedAt: pwgT0}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.UserTOTPSealedList(ctx)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("list = %+v err=%v, want %+v", got, err, want)
	}
}

func testOIDCSigningKeyListAllReadsBothTables(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i, alg := range []string{"ML-DSA-65", store.OIDCAlgES256} {
		if err := s.OIDCSigningKeyCreate(ctx, store.OIDCSigningKeyRow{Alg: alg, KID: alg + "-k", PublicJWK: `{"kty":"x"}`,
			PrivateSealed: sealedText("k1", "YQ=="), CreatedAt: pwgT0, ActiveAt: pwgT0.Add(time.Hour), Generation: int64(i + 1)}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.OIDCSigningKeyListAll(ctx)
	if err != nil || len(got) != 2 || got[0].Alg != store.OIDCAlgES256 || got[1].Alg != "ML-DSA-65" {
		t.Fatalf("list = %+v err=%v, want the ES256 key then the ML-DSA-65 one", got, err)
	}
	for i, k := range got {
		if k.KID != k.Alg+"-k" || k.PrivateSealed != sealedText("k1", "YQ==") || !k.ActiveAt.Equal(pwgT0.Add(time.Hour)) || k.Generation != int64(2-i) {
			t.Errorf("key %+v does not read back as written", k)
		}
	}
}

// queuedRunWith makes a queued run holding input and returns its id.
func queuedRunWith(t *testing.T, s store.Store, tenant, agentID, input string) string {
	t.Helper()
	run := newQueuedRun(t, s, tenant, "alice", agentID)
	if err := s.SetQueuedInput(context.Background(), run.ID, json.RawMessage(input)); err != nil {
		t.Fatal(err)
	}
	return run.ID
}

func sameJSON(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal([]byte(a), &x); err != nil {
		t.Fatalf("%q is not JSON: %v", a, err)
	}
	if err := json.Unmarshal([]byte(b), &y); err != nil {
		t.Fatalf("%q is not JSON: %v", b, err)
	}
	return reflect.DeepEqual(x, y)
}

func testOperatorTokenHashListReturnsWhatStillAuthenticates(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := pwgT0
	mk := func(id, tenant string, retired, expires time.Time) {
		t.Helper()
		// One name in two tenants: a read by name would count it twice.
		if _, err := s.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: id, Name: "n-" + id[:1], TenantID: tenant, Subject: "s-" + id,
			TokenHash: "h-" + id, AllowedScopes: []string{"runs:read"}, CreatedAt: now.Add(-time.Hour), RetiredAt: retired, ExpiresAt: expires}); err != nil {
			t.Fatal(err)
		}
	}
	mk("a1", "acme", time.Time{}, time.Time{})
	mk("a2", "globex", time.Time{}, now.Add(time.Hour))
	mk("b1", "acme", now.Add(time.Hour), time.Time{}) // inside its rotation grace
	mk("c1", "acme", now.Add(-time.Hour), time.Time{})
	mk("d1", "acme", time.Time{}, now.Add(-time.Hour))
	mk("e1", "acme", now, time.Time{}) // retired at this instant
	var want []store.TokenHashRow
	for _, r := range [][2]string{{"a1", "acme"}, {"a2", "globex"}, {"b1", "acme"}} {
		want = append(want, store.TokenHashRow{DefID: r[0], TenantID: r[1], Subject: "s-" + r[0], TokenHash: "h-" + r[0]})
	}
	got, err := s.OperatorTokenHashList(ctx, now)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("list = %+v err=%v, want %+v", got, err, want)
	}
}

func testQueuedSecretsListReturnsOnlyTheSealedPart(t *testing.T, s store.Store) {
	ctx := context.Background()
	const prompt = "the-prompt-text"
	with := queuedRunWith(t, s, "acme", "a_je_1", `{"input":{"agent":"`+prompt+`"},"secrets":`+sealedText("k1", "YQ==")+`}`)
	queuedRunWith(t, s, "acme", "a_je_2", `{"input":{"agent":"chat"}}`)
	queuedRunWith(t, s, "acme", "a_je_3", `{"input":{"agent":"chat"},"secrets":null}`)
	ended := queuedRunWith(t, s, "acme", "a_je_4", `{"secrets":`+sealedText("k1", "Yg==")+`}`)
	if err := s.EndQueuedRun(ctx, ended, store.RunCancelled, "cancelled", ""); err != nil {
		t.Fatal(err)
	}
	got, err := s.QueuedSecretsList(ctx)
	if err != nil || len(got) != 1 || got[0].RunID != with || got[0].TenantID != "acme" {
		t.Fatalf("list = %+v err=%v, want only run %s", got, err, with)
	}
	if !sameJSON(t, got[0].Secrets, sealedText("k1", "YQ==")) || strings.Contains(got[0].Secrets, prompt) {
		t.Fatalf("secrets = %s, want the envelope alone", got[0].Secrets)
	}
}

func testPepperCountsAndHolders(t *testing.T, s store.Store) {
	ctx := context.Background()
	const p1, p2 = "pw1:1111111111111111", "pw1:2222222222222222"
	mac := func(c string) string { return strings.Repeat(c, 64) }
	for _, r := range []store.UserCredentialRow{
		{TenantID: "acme", Subject: "alice", PepperKID: p1},
		{TenantID: "acme", Subject: "bob", PepperKID: p2},
		{TenantID: "globex", Subject: "alice", PepperKID: p1},
	} {
		r.Kind, r.PHC, r.UpdatedAt = store.CredentialKindPassword, "$argon2id$x", pwgT0
		if err := s.UserCredentialSet(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := s.UserCredentialPepperCounts(ctx)
	if want := map[string]int64{p1: 2, p2: 1}; err != nil || !reflect.DeepEqual(counts, want) {
		t.Fatalf("password counts = %v err=%v, want %v", counts, err, want)
	}
	holders, err := s.UserCredentialPepperHolders(ctx)
	if want := []store.PepperHolder{{TenantID: "acme", Subject: "alice", PepperKID: p1, Rows: 1},
		{TenantID: "acme", Subject: "bob", PepperKID: p2, Rows: 1}, {TenantID: "globex", Subject: "alice", PepperKID: p1, Rows: 1}}; err != nil || !reflect.DeepEqual(holders, want) {
		t.Fatalf("password holders = %+v err=%v, want %+v", holders, err, want)
	}

	// Recovery codes of both stored forms; a used one needs no key.
	if err := s.UserRecoveryCodesReplace(ctx, "acme", "alice", []string{mac("a"), mac("b"), p1 + ":" + mac("c")}, pwgT0); err != nil {
		t.Fatal(err)
	}
	if err := s.UserRecoveryCodesReplace(ctx, "acme", "bob", []string{p2 + ":" + mac("d"), p2 + ":" + mac("e")}, pwgT0); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.UserRecoveryCodeConsume(ctx, "acme", "bob", p2+":"+mac("e"), pwgT0); err != nil || !ok {
		t.Fatalf("consume = %v err=%v", ok, err)
	}
	counts, err = s.UserRecoveryCodePepperCounts(ctx)
	if want := map[string]int64{"": 2, p1: 1, p2: 1}; err != nil || !reflect.DeepEqual(counts, want) {
		t.Fatalf("recovery counts = %v err=%v, want %v", counts, err, want)
	}
	holders, err = s.UserRecoveryCodePepperHolders(ctx)
	if want := []store.PepperHolder{{TenantID: "acme", Subject: "alice", PepperKID: "", Rows: 2},
		{TenantID: "acme", Subject: "alice", PepperKID: p1, Rows: 1}, {TenantID: "acme", Subject: "bob", PepperKID: p2, Rows: 1}}; err != nil || !reflect.DeepEqual(holders, want) {
		t.Fatalf("recovery holders = %+v err=%v, want %+v", holders, err, want)
	}
}

// Each reseal writes only over the value it was read with, changes only that
// value, and brings no deleted row back.
func testResealWritesAreCompareAndSet(t *testing.T, s store.Store) {
	ctx := context.Background()
	oldV, newV := sealedText("k1", "YQ=="), sealedText("k2", "Yg==")
	wrote := func(what string, want bool) func(bool, error) {
		return func(got bool, err error) {
			t.Helper()
			if err != nil || got != want {
				t.Errorf("%s: wrote = %v err=%v, want %v", what, got, err, want)
			}
		}
	}

	exp := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	if _, err := s.CredentialDefPut(ctx, credentialdef.Row{TenantID: "acme", Scope: "user", ScopeID: "alice", Name: "gh",
		Backend: "inline", Definition: json.RawMessage(`{"value":` + oldV + `}`), ExpiresAt: &exp}); err != nil {
		t.Fatal(err)
	}
	cred, err := s.CredentialDefGet(ctx, "acme", "user", "alice", "gh")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond) // an updated_at that moved would show
	def := json.RawMessage(`{"value":` + newV + `}`)
	wrote("credential", true)(s.CredentialDefReseal(ctx, cred, def))
	wrote("credential, stale", false)(s.CredentialDefReseal(ctx, cred, json.RawMessage(`{"value":"other"}`)))
	got, err := s.CredentialDefGet(ctx, "acme", "user", "alice", "gh")
	if err != nil || !sameJSON(t, string(got.Definition), string(def)) {
		t.Fatalf("credential = %s err=%v, want the first write", got.Definition, err)
	}
	got.Definition, cred.Definition = nil, nil
	if !reflect.DeepEqual(got, cred) {
		t.Errorf("the reseal changed the row: %+v, was %+v", got, cred)
	}

	if err := s.UserTOTPPut(ctx, store.UserTOTPRow{TenantID: "acme", Subject: "alice", Sealed: oldV, CreatedAt: pwgT0}); err != nil {
		t.Fatal(err)
	}
	totp := store.TOTPSealedRow{TenantID: "acme", Subject: "alice", Sealed: oldV}
	wrote("totp", true)(s.UserTOTPReseal(ctx, totp, newV))
	wrote("totp, stale", false)(s.UserTOTPReseal(ctx, totp, "other"))
	wrote("totp of another tenant", false)(s.UserTOTPReseal(ctx, store.TOTPSealedRow{TenantID: "globex", Subject: "alice", Sealed: newV}, "other"))

	for i, alg := range []string{store.OIDCAlgES256, "ML-DSA-65"} {
		k := store.OIDCSigningKeyRow{Alg: alg, KID: "kid", PublicJWK: `{}`, PrivateSealed: oldV, CreatedAt: pwgT0, ActiveAt: pwgT0, Generation: int64(i + 1)}
		if err := s.OIDCSigningKeyCreate(ctx, k); err != nil {
			t.Fatal(err)
		}
		wrote(alg, true)(s.OIDCSigningKeyReseal(ctx, k, newV+alg))
		wrote(alg+", stale", false)(s.OIDCSigningKeyReseal(ctx, k, "other"))
	}
	keys, err := s.OIDCSigningKeyListAll(ctx)
	if err != nil || len(keys) != 2 || keys[0].PrivateSealed != newV+keys[0].Alg || keys[1].PrivateSealed != newV+keys[1].Alg {
		t.Errorf("signing keys = %+v err=%v, want each its own write", keys, err)
	}

	// Keys in the prompt that look like paths, and numbers JSON readers round.
	run := queuedRunWith(t, s, "acme", "a_je_cas", `{"input":{"a.b":"$.secrets","n":12345678901234567890},"secrets":`+oldV+`,"z":[1,null]}`)
	queued, err := s.QueuedSecretsList(ctx)
	if err != nil || len(queued) != 1 {
		t.Fatalf("queued = %+v err=%v", queued, err)
	}
	wrote("queued", true)(s.QueuedSecretsReseal(ctx, queued[0], newV))
	wrote("queued, stale", false)(s.QueuedSecretsReseal(ctx, queued[0], `{}`))
	list, err := s.ListQueuedRuns(ctx, "", time.Now().Add(time.Hour))
	if err != nil || len(list) != 1 || !sameJSON(t, string(list[0].Input), `{"input":{"a.b":"$.secrets","n":12345678901234567890},"secrets":`+newV+`,"z":[1,null]}`) {
		t.Fatalf("queued request = %+v err=%v, want only its secrets changed", list, err)
	}
	if !strings.Contains(string(list[0].Input), "12345678901234567890") {
		t.Errorf("a number in the request changed: %s", list[0].Input)
	}
	queued, err = s.QueuedSecretsList(ctx)
	if err != nil || len(queued) != 1 {
		t.Fatalf("queued = %+v err=%v", queued, err)
	}
	if err := s.EndQueuedRun(ctx, run, store.RunCancelled, "cancelled", ""); err != nil {
		t.Fatal(err)
	}
	wrote("queued, ended", false)(s.QueuedSecretsReseal(ctx, queued[0], oldV))

	if _, err := s.CredentialDefDelete(ctx, "acme", "user", "alice", "gh"); err != nil {
		t.Fatal(err)
	}
	got.Definition = def
	wrote("credential, deleted", false)(s.CredentialDefReseal(ctx, got, def))
}

// keyRotationTests are the RFC JE cases, appended to Run's table (kept out
// of it so Run stays within its length allowance).
func keyRotationTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"UserTOTPSealedListReadsEveryTenant", testUserTOTPSealedListReadsEveryTenant},
		{"OIDCSigningKeyListAllReadsBothTables", testOIDCSigningKeyListAllReadsBothTables},
		{"OperatorTokenHashListReturnsWhatStillAuthenticates", testOperatorTokenHashListReturnsWhatStillAuthenticates},
		{"QueuedSecretsListReturnsOnlyTheSealedPart", testQueuedSecretsListReturnsOnlyTheSealedPart},
		{"PepperCountsAndHolders", testPepperCountsAndHolders},
		{"ResealWritesAreCompareAndSet", testResealWritesAreCompareAndSet},
	}
}
