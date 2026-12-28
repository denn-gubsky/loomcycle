package keyrotationtest

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auditchain"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/keyrotation"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Factory opens a fresh, empty database and returns its cleanup.
type Factory func(t *testing.T) (store.Store, func())

type contractCase struct {
	name string
	fn   func(*testing.T, store.Store)
}

// Run runs the key rotation contract against a backend.
func Run(t *testing.T, factory Factory) {
	t.Helper()
	for _, tc := range append([]contractCase{
		{"StatusCountsEveryStoreByKey", testStatusCountsEveryStoreByKey},
		{"StatusCountsARowWithSeveralValuesOnce", testStatusCountsARowWithSeveralValuesOnce},
		{"StatusCountsRetiredVersionsApart", testStatusCountsRetiredVersionsApart},
		{"StatusRepeatsNoTextOfADamagedRow", testStatusRepeatsNoTextOfADamagedRow},
		{"StatusLeavesOutTokensUnderAnExplicitPepper", testStatusLeavesOutTokensUnderAnExplicitPepper},
		{"StatusSeesARestartOverlapOnlyInAFullRead", testStatusSeesARestartOverlapOnlyInAFullRead},
		{"StatusReadsThePrunedChainsAnchor", testStatusReadsThePrunedChainsAnchor},
		{"ListLeftNamesOnlyWhatPeopleMustMove", testListLeftNamesOnlyWhatPeopleMustMove},
	}, resealCases()...) {
		t.Run(tc.name, func(t *testing.T) {
			st, cleanup := factory(t)
			defer cleanup()
			tc.fn(t, st)
		})
	}
}

func survey(t *testing.T, st store.Store, keys keyrotation.Keys) keyrotation.Status {
	t.Helper()
	s, err := keyrotation.Survey(context.Background(), st, keys, true)
	ok(t, err)
	return s
}

func wantRows(t *testing.T, s keyrotation.Status, name string, class keyrotation.Class, want int64) {
	t.Helper()
	if got := s.Store(name).Rows(class); got != want {
		t.Errorf("%s: %d rows %s, want %d (%+v)", name, got, class, want, s.Store(name).Counts)
	}
}

func testStatusCountsEveryStoreByKey(t *testing.T, st store.Store) {
	a, b := Key('a'), Key('b')
	Fill(t, st, a, "old")

	// One key: everything is under it and nothing is left to do.
	s := survey(t, st, Keys(t, a, ""))
	if s.PreviousKey != "" || len(s.Needs) != 0 || s.Needs == nil {
		t.Fatalf("one key: previous=%q needs=%v, want none and a non-nil list", s.PreviousKey, s.Needs)
	}
	for name, n := range SealedRows {
		wantRows(t, s, name, keyrotation.ClassCurrent, n)
	}

	// The key changed: every store shows its old rows, and each kind of work.
	old := survey(t, st, Keys(t, b, a))
	for name, n := range SealedRows {
		wantRows(t, old, name, keyrotation.ClassPrevious, n)
		if c := old.Store(name).Counts; len(c) != 1 || c[0].KeyID != old.PreviousKey {
			t.Errorf("%s: counts %+v, want one naming key %s", name, c, old.PreviousKey)
		}
	}
	for _, name := range []string{keyrotation.StoreOperatorTokens, keyrotation.StorePasswords, keyrotation.StoreRecoveryCodes} {
		wantRows(t, old, name, keyrotation.ClassPrevious, 1)
		if c := old.Store(name).Counts[0]; c.KeyID != "" {
			t.Errorf("%s names a key id %q; its rows record a pepper, not a master key", name, c.KeyID)
		}
	}
	wantRows(t, old, keyrotation.StoreRecoveryCodes, keyrotation.ClassNotRecorded, 1)
	// The tenant's 3 rows and head, the operator chain's opening record and head.
	wantRows(t, old, keyrotation.StoreAuditChain, keyrotation.ClassPrevious, 6)
	if want := []string{keyrotation.NeedReseal, keyrotation.NeedAudit, keyrotation.NeedPeople}; !reflect.DeepEqual(old.Needs, want) {
		t.Errorf("needs = %v, want %v", old.Needs, want)
	}

	// New rows are counted beside the old ones.
	Fill(t, st, b, "new")
	both := survey(t, st, Keys(t, b, a))
	for name, n := range SealedRows {
		wantRows(t, both, name, keyrotation.ClassPrevious, n)
		wantRows(t, both, name, keyrotation.ClassCurrent, n)
	}

	// The old key removed too early: its rows are under an unknown key.
	lost := survey(t, st, Keys(t, b, ""))
	for name, n := range SealedRows {
		wantRows(t, lost, name, keyrotation.ClassOther, n)
	}
	// Four rows, and the operator chain's head: only the tenant's head moved.
	wantRows(t, lost, keyrotation.StoreAuditChain, keyrotation.ClassOther, 5)
	if len(lost.Needs) != 0 {
		t.Errorf("no previous key: needs = %v, want none", lost.Needs)
	}
	if same := Keys(t, a, a); same.PreviousID() != "" {
		t.Error("a previous key equal to the current one counts as a previous key")
	}
}

// putDefinition replaces a credential's definition with edited bytes, as a
// database writer or an older bug could.
func putDefinition(t *testing.T, st store.Store, name string, edit func(map[string]any)) {
	t.Helper()
	ctx := context.Background()
	rows, err := st.CredentialDefListAll(ctx)
	ok(t, err)
	i := slices.IndexFunc(rows, func(r credentialdef.Row) bool { return r.Name == name })
	if i < 0 {
		t.Fatalf("no credential %s", name)
	}
	var d map[string]any
	ok(t, json.Unmarshal(rows[i].Definition, &d))
	edit(d)
	rows[i].Definition, err = json.Marshal(d)
	ok(t, err)
	_, err = st.CredentialDefPut(ctx, rows[i])
	ok(t, err)
}

func testStatusCountsARowWithSeveralValuesOnce(t *testing.T, st store.Store) {
	a, b, c := Key('a'), Key('b'), Key('c')
	r := Fill(t, st, a, "old")
	bID, err := credential.KeyID(b)
	ok(t, err)
	// The crypto key's second version is under b, its first still under a.
	putDefinition(t, st, r.Crypto, func(d map[string]any) {
		d["versions"].([]any)[1].(map[string]any)["value"].(map[string]any)["key_id"] = bID
	})
	s := survey(t, st, Keys(t, b, a))
	wantRows(t, s, keyrotation.StoreCredentials, keyrotation.ClassPrevious, SealedRows[keyrotation.StoreCredentials])
	wantRows(t, s, keyrotation.StoreCredentials, keyrotation.ClassCurrent, 0)
	// Under b and c, one version opens and one does not: the row is not fine.
	s = survey(t, st, Keys(t, b, c))
	wantRows(t, s, keyrotation.StoreCredentials, keyrotation.ClassOther, SealedRows[keyrotation.StoreCredentials])
}

// A retired version of a Crypto key keeps no key needed: nothing resolves it
// again, so a survey reports it beside the counts.
func testStatusCountsRetiredVersionsApart(t *testing.T, st store.Store) {
	a, b, c := Key('a'), Key('b'), Key('c')
	r := Fill(t, st, a, "old")
	bID, err := credential.KeyID(b)
	ok(t, err)
	putDefinition(t, st, r.Crypto, func(d map[string]any) {
		d["versions"].([]any)[1].(map[string]any)["value"].(map[string]any)["key_id"] = bID
		d["min_version"] = 2
	})
	s := survey(t, st, Keys(t, b, a))
	wantRows(t, s, keyrotation.StoreCredentials, keyrotation.ClassPrevious, SealedRows[keyrotation.StoreCredentials]-1)
	wantRows(t, s, keyrotation.StoreCredentials, keyrotation.ClassCurrent, 1)
	if want := (keyrotation.RetiredVersions{Previous: 1}); s.Retired != want {
		t.Errorf("retired = %+v, want %+v", s.Retired, want)
	}
	if s = survey(t, st, Keys(t, b, c)); s.Retired != (keyrotation.RetiredVersions{Other: 1}) {
		t.Errorf("under an unknown key: retired = %+v, want 1 other", s.Retired)
	}
}

func testStatusRepeatsNoTextOfADamagedRow(t *testing.T, st store.Store) {
	ctx := context.Background()
	a := Key('a')
	const planted = "\x1b[31mplanted text"
	put := func(name, keyID string) {
		def, err := json.Marshal(map[string]any{"value": map[string]string{"key_id": keyID, "nonce": "", "ciphertext": ""}})
		ok(t, err)
		_, err = st.CredentialDefPut(ctx, credentialdef.Row{TenantID: Tenant, Scope: "tenant", Name: name, Backend: credential.BackendInline, Definition: def})
		ok(t, err)
	}
	put("planted", planted)
	for i := range 40 {
		put(fmt.Sprintf("many-%d", i), fmt.Sprintf("%016x", i))
	}
	_, err := st.CredentialDefPut(ctx, credentialdef.Row{TenantID: Tenant, Scope: "tenant", Name: "shape", Backend: credential.BackendInline, Definition: json.RawMessage(`["not","an","object"]`)})
	ok(t, err)
	ok(t, st.UserTOTPPut(ctx, store.UserTOTPRow{TenantID: Tenant, Subject: "s", Sealed: "not json", CreatedAt: time.Now()}))

	s := survey(t, st, Keys(t, a, ""))
	wantRows(t, s, keyrotation.StoreCredentials, keyrotation.ClassOther, 42)
	wantRows(t, s, keyrotation.StoreTOTPSecrets, keyrotation.ClassOther, 1)
	if n := len(s.Store(keyrotation.StoreCredentials).Counts); n > 17 {
		t.Errorf("%d separate unknown key ids listed, want a bounded number", n)
	}
	raw, err := json.Marshal(s)
	ok(t, err)
	if strings.Contains(string(raw), "planted") {
		t.Errorf("the status repeats text from a row: %s", raw)
	}
}

func testStatusLeavesOutTokensUnderAnExplicitPepper(t *testing.T, st store.Store) {
	ctx := context.Background()
	b := Key('b')
	const pepper = "explicit-pepper"
	_, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: "def_x", Name: "x", TenantID: Tenant, Subject: "s", TokenHash: auth.HashToken(pepper, "lct_x")})
	ok(t, err)
	for name, tc := range map[string]struct {
		hasher auth.TokenHasher
		other  int64
	}{
		"explicit alone":           {auth.NewTokenHasher(pepper, "", ""), 0},
		"explicit kept as legacy":  {Tokens(t, b, "").WithLegacy(pepper), 0},
		"derived, untagged unused": {Tokens(t, b, ""), 1},
	} {
		keys, err := keyrotation.NewKeys(b, "", tc.hasher)
		ok(t, err)
		s := survey(t, st, keys)
		if got := s.Store(keyrotation.StoreOperatorTokens).Rows(keyrotation.ClassOther); got != tc.other {
			t.Errorf("%s: %d tokens under an unknown key, want %d", name, got, tc.other)
		}
	}
}

func testStatusSeesARestartOverlapOnlyInAFullRead(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := Key('a'), Key('b')
	Record(t, st, a, 2)
	Record(t, st, b, 2)
	keys := Keys(t, b, a)
	if s := survey(t, st, keys); s.Audit.Overlap != 0 {
		t.Fatalf("a clean key change: %+v, want no overlap", s.Audit)
	}
	Record(t, st, a, 3) // a replica still on the old key
	s := survey(t, st, keys)
	if s.Audit.Overlap != 3 || s.Audit.OverlapChains != 1 {
		t.Fatalf("overlap = %+v, want 3 rows in 1 chain", s.Audit)
	}
	sampled, err := keyrotation.Survey(ctx, st, keys, false)
	ok(t, err)
	chain := sampled.Store(keyrotation.StoreAuditChain)
	if !chain.Partial || s.Store(keyrotation.StoreAuditChain).Partial {
		t.Errorf("partial: sampled=%v full=%v, want only the sample marked", chain.Partial, s.Store(keyrotation.StoreAuditChain).Partial)
	}
	if n := chain.Rows(keyrotation.ClassCurrent) + chain.Rows(keyrotation.ClassPrevious); n != 4 {
		t.Errorf("the sample checked %d signatures, want a head and an oldest row for each of 2 chains", n)
	}
	if !slices.Contains(sampled.Needs, keyrotation.NeedAudit) {
		t.Errorf("sample: needs = %v, want audit", sampled.Needs)
	}
}

func testStatusReadsThePrunedChainsAnchor(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := Key('a'), Key('b')
	Record(t, st, a, 3)
	aKey, err := credential.DeriveAuditChainKey(a)
	ok(t, err)
	// Prune under the old key, then go on under the new one: the anchor alone
	// still needs the old key in the tenant's chain.
	if n, err := auditchain.Prune(ctx, st, auditchain.ChainKeys{Current: aKey}, Tenant, time.Now().Add(time.Hour)); err != nil || n != 3 {
		t.Fatalf("prune = %d, %v", n, err)
	}
	Record(t, st, b, 1)
	head, err := st.AuditHeadGet(ctx, Tenant)
	ok(t, err)
	if head.AnchorSeq != 3 {
		t.Fatalf("anchor at %d, want 3", head.AnchorSeq)
	}
	for _, full := range []bool{true, false} {
		s, err := keyrotation.Survey(ctx, st, Keys(t, b, a), full)
		ok(t, err)
		// The anchor, and the operator chain's opening record and head.
		wantRows(t, s, keyrotation.StoreAuditChain, keyrotation.ClassPrevious, 3)
		wantRows(t, s, keyrotation.StoreAuditChain, keyrotation.ClassCurrent, 2)
	}
}

func testListLeftNamesOnlyWhatPeopleMustMove(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := Key('a'), Key('b')
	r := Fill(t, st, a, "old")
	Fill(t, st, b, "new")
	got, err := keyrotation.ListLeft(ctx, st, Keys(t, b, a))
	ok(t, err)
	person := func(name string, c keyrotation.Class, subject string) keyrotation.Left {
		return keyrotation.Left{Store: name, Key: c, Tenant: Tenant, Subject: subject, Rows: 1}
	}
	want := []keyrotation.Left{
		{Store: keyrotation.StoreOperatorTokens, Key: keyrotation.ClassPrevious, DefID: r.TokenDefID, Tenant: Tenant, Subject: r.Subject, Rows: 1},
		person(keyrotation.StorePasswords, keyrotation.ClassPrevious, r.Subject),
		// A code of the new person's stored bare may be under either key.
		person(keyrotation.StoreRecoveryCodes, keyrotation.ClassNotRecorded, "subject-new"),
		person(keyrotation.StoreRecoveryCodes, keyrotation.ClassNotRecorded, r.Subject),
		person(keyrotation.StoreRecoveryCodes, keyrotation.ClassPrevious, r.Subject),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("left:\n got %+v\nwant %+v", got, want)
	}
	if got, err := keyrotation.ListLeft(ctx, st, Keys(t, b, "")); err != nil || len(got) != 0 {
		t.Errorf("no previous key: left = %+v err=%v, want nothing", got, err)
	}
}
