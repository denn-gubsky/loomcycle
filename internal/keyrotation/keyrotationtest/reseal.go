package keyrotationtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authgate/password"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/keyrotation"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func resealCases() []contractCase {
	return []contractCase{
		{"ResealFinishesARotationOfTheSealedStores", testResealFinishesARotation},
		{"ResealChangesNothingButTheSeal", testResealChangesNothingButTheSeal},
		{"ResealDryRunWritesNothing", testResealDryRunWritesNothing},
		{"ResealGoesOnAfterACrash", testResealGoesOnAfterACrash},
		{"ResealNeverOverwritesAConcurrentWrite", testResealNeverOverwritesAConcurrentWrite},
		{"ResealLeavesWhatDoesNotOpen", testResealLeavesWhatDoesNotOpen},
		{"ResealIsNotHeldByARetiredVersion", testResealIsNotHeldByARetiredVersion},
		{"ResealLeavesAnOAuthCredentialInUse", testResealLeavesAnOAuthCredentialInUse},
	}
}

func reseal(t *testing.T, st keyrotation.SurveyStore, keys keyrotation.Keys, write bool) []keyrotation.Resealed {
	t.Helper()
	done, err := keyrotation.Reseal(context.Background(), st, keys, write)
	ok(t, err)
	return done
}

func result(done []keyrotation.Resealed, name string) keyrotation.Resealed {
	i := slices.IndexFunc(done, func(r keyrotation.Resealed) bool { return r.Store == name })
	return done[i]
}

// Opens checks that every sealed value of r opens under key alone, and is
// the one Fill wrote.
func Opens(t *testing.T, st store.Store, key string, r Rows) {
	t.Helper()
	ctx := context.Background()
	sealer, err := credential.NewSealer(key, "")
	ok(t, err)
	eng := credential.NewEngine(st, sealer)
	check := func(what string, got, want []byte, err error) {
		t.Helper()
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s does not open under the key alone: %v", what, err)
		}
	}
	res, _, err := eng.Resolve(ctx, Tenant, "", r.Subject, r.Plain)
	check("the credential", []byte(res.Value), []byte(r.Secret), err)
	res, _, err = eng.ResolveFor(netguard.WithPinnable(ctx), Tenant, "", r.Subject, r.Bound, "https://api.example.test/v1")
	check("the credential with allowed URLs", []byte(res.Value), []byte(r.Secret), err)
	crypto, _, err := eng.ResolveCryptoKey(ctx, Tenant, "", r.Subject, r.Crypto, credential.Scopes{User: true})
	check("the crypto key's first version", crypto.Versions[1], r.V1, err)
	check("the crypto key's second version", crypto.Versions[2], r.V2, err)
	kms, _, err := eng.ResolveCryptoKey(ctx, Tenant, "", r.Subject, r.KMS, credential.Scopes{User: true})
	if err != nil || kms.External == nil {
		t.Errorf("the KMS reference does not open under the key alone: %v", err)
	} else {
		check("the KMS reference", kms.External.Ref, r.Ref, nil)
	}
	oauth, err := st.CredentialDefGet(ctx, Tenant, "user", r.Subject, r.OAuth)
	ok(t, err)
	// Nothing outside credential hands out an OAuth client secret. A reseal
	// to a third key opens it, with the binding it was sealed with.
	third, err := credential.NewSealer(Key('z'), key)
	ok(t, err)
	if _, _, err := third.ResealRow(oauth, time.Now()); err != nil {
		t.Errorf("the OAuth credential does not open under the key alone: %v", err)
	}
	totp, err := st.UserTOTPGet(ctx, Tenant, r.Subject)
	ok(t, err)
	secret, err := password.OpenTOTP(sealer, Tenant, r.Subject, totp.Sealed)
	check("the authenticator secret", secret, r.TOTP, err)
	open := func(envelope string, id credential.Identity) ([]byte, error) {
		var s credential.Sealed
		ok(t, json.Unmarshal([]byte(envelope), &s))
		return sealer.Open(s, id)
	}
	signing, err := st.OIDCSigningKeyListAll(ctx)
	ok(t, err)
	for _, k := range signing {
		if k.KID == r.OIDCKIDs[k.Alg] {
			got, err := open(k.PrivateSealed, credential.Identity{Scope: "oidc_signing_key", Name: k.KID})
			check("the "+k.Alg+" signing key", got, r.OIDCPrivate, err)
		}
	}
	queued, err := st.QueuedSecretsList(ctx)
	ok(t, err)
	for _, q := range queued {
		if q.RunID == r.RunID {
			got, err := open(q.Secrets, credential.Identity{TenantID: Tenant, Scope: "queued_run", ScopeID: q.RunID, Name: "run_secrets"})
			check("the queued run's secrets", got, []byte(r.QueuedSecrets), err)
		}
	}
}

func testResealFinishesARotation(t *testing.T, st store.Store) {
	a, b := Key('a'), Key('b')
	r := Fill(t, st, a, "old")
	keys := Keys(t, b, a)
	done := reseal(t, st, keys, true)
	for name, n := range SealedRows {
		if got := result(done, name); got.Moved != n || got.Unopened != 0 || got.Busy != 0 {
			t.Errorf("%s: %+v, want %d moved", name, got, n)
		}
	}
	s := survey(t, st, keys)
	for name, n := range SealedRows {
		wantRows(t, s, name, keyrotation.ClassPrevious, 0)
		wantRows(t, s, name, keyrotation.ClassCurrent, n)
	}
	// The rest is not this command's and still needs the old key.
	if want := []string{keyrotation.NeedAudit, keyrotation.NeedPeople}; !reflect.DeepEqual(s.Needs, want) {
		t.Errorf("needs = %v, want %v", s.Needs, want)
	}
	Opens(t, st, b, r)
	for _, again := range reseal(t, st, keys, true) {
		if again.Moved != 0 {
			t.Errorf("a second run moved %d rows of %s", again.Moved, again.Store)
		}
	}
}

// without returns a definition with its envelopes taken out.
func without(t *testing.T, def json.RawMessage) any {
	t.Helper()
	var d any
	ok(t, json.Unmarshal(def, &d))
	var strip func(any)
	strip = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			if _, sealed := v["ciphertext"]; sealed {
				clear(v)
			}
			for _, x := range v {
				strip(x)
			}
		case []any:
			for _, x := range v {
				strip(x)
			}
		}
	}
	strip(d)
	return d
}

func queuedInput(ctx context.Context, st store.Store, runID string) (json.RawMessage, error) {
	list, err := st.ListQueuedRuns(ctx, "", time.Now().Add(time.Hour))
	if err != nil {
		return nil, err
	}
	for _, q := range list {
		if q.Run.ID == runID {
			return q.Input, nil
		}
	}
	return nil, errors.New("the queued run is not listed")
}

func testResealChangesNothingButTheSeal(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := Key('a'), Key('b')
	r := Fill(t, st, a, "old")
	// A field a newer release wrote.
	putDefinition(t, st, r.Crypto, func(d map[string]any) { d["from_a_newer_release"] = "kept" })
	before, err := st.CredentialDefListAll(ctx)
	ok(t, err)
	totpBefore, err := st.UserTOTPGet(ctx, Tenant, r.Subject)
	ok(t, err)
	oidcBefore, err := st.OIDCSigningKeyListAll(ctx)
	ok(t, err)
	inputBefore, err := queuedInput(ctx, st, r.RunID)
	ok(t, err)
	time.Sleep(5 * time.Millisecond) // an updated_at that moved would show
	reseal(t, st, Keys(t, b, a), true)

	after, err := st.CredentialDefListAll(ctx)
	ok(t, err)
	for i := range before {
		x, y := before[i], after[i]
		if !reflect.DeepEqual(without(t, x.Definition), without(t, y.Definition)) {
			t.Errorf("the reseal changed more of a %s definition than its values", x.Backend)
		}
		x.Definition, y.Definition = nil, nil
		if !reflect.DeepEqual(x, y) {
			t.Errorf("the reseal changed the row: %+v, was %+v", y, x)
		}
	}
	totpAfter, err := st.UserTOTPGet(ctx, Tenant, r.Subject)
	ok(t, err)
	totpBefore.Sealed, totpAfter.Sealed = "", ""
	if !reflect.DeepEqual(totpBefore, totpAfter) {
		t.Errorf("totp row = %+v, was %+v", totpAfter, totpBefore)
	}
	oidcAfter, err := st.OIDCSigningKeyListAll(ctx)
	ok(t, err)
	for i := range oidcBefore {
		oidcBefore[i].PrivateSealed, oidcAfter[i].PrivateSealed = "", ""
	}
	if !reflect.DeepEqual(oidcBefore, oidcAfter) {
		t.Errorf("signing keys = %+v, were %+v", oidcAfter, oidcBefore)
	}
	inputAfter, err := queuedInput(ctx, st, r.RunID)
	ok(t, err)
	if !reflect.DeepEqual(without(t, inputBefore), without(t, inputAfter)) {
		t.Error("the reseal changed more of a queued request than its secrets")
	}
}

func testResealDryRunWritesNothing(t *testing.T, st store.Store) {
	a, b := Key('a'), Key('b')
	r := Fill(t, st, a, "old")
	done := reseal(t, st, Keys(t, b, a), false)
	for name, n := range SealedRows {
		if got := result(done, name); got.Moved != n {
			t.Errorf("%s: %+v, want %d planned", name, got, n)
		}
	}
	Opens(t, st, a, r)
}

// interferingStore runs before each reseal write.
type interferingStore struct {
	store.Store
	before func(store string) error
}

func (s *interferingStore) CredentialDefReseal(ctx context.Context, row credentialdef.Row, def json.RawMessage) (bool, error) {
	if err := s.before(row.Name); err != nil {
		return false, err
	}
	return s.Store.CredentialDefReseal(ctx, row, def)
}

func (s *interferingStore) UserTOTPReseal(ctx context.Context, row store.TOTPSealedRow, sealed string) (bool, error) {
	if err := s.before(keyrotation.StoreTOTPSecrets); err != nil {
		return false, err
	}
	return s.Store.UserTOTPReseal(ctx, row, sealed)
}

func testResealGoesOnAfterACrash(t *testing.T, st store.Store) {
	a, b := Key('a'), Key('b')
	r := Fill(t, st, a, "old")
	keys := Keys(t, b, a)
	stop := errors.New("the process was stopped")
	n := 0
	done, err := keyrotation.Reseal(context.Background(), &interferingStore{Store: st, before: func(string) error {
		if n++; n > 2 {
			return stop
		}
		return nil
	}}, keys, true)
	if !errors.Is(err, stop) || result(done, keyrotation.StoreCredentials).Moved != 2 {
		t.Fatalf("stopped run = %+v err=%v, want 2 rows moved and the error", done, err)
	}
	// In between, a server with both keys opens every row.
	both, err := credential.NewSealer(b, a)
	ok(t, err)
	if v, _, err := credential.NewEngine(st, both).Resolve(context.Background(), Tenant, "", r.Subject, r.Plain); err != nil || v.Value != r.Secret {
		t.Errorf("half way, a server with both keys cannot open a credential: %v", err)
	}
	rest := reseal(t, st, keys, true)
	if got := result(rest, keyrotation.StoreCredentials).Moved; got != SealedRows[keyrotation.StoreCredentials]-2 {
		t.Errorf("the second run moved %d credentials, want the other %d", got, SealedRows[keyrotation.StoreCredentials]-2)
	}
	Opens(t, st, b, r)
}

func testResealNeverOverwritesAConcurrentWrite(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := Key('a'), Key('b')
	r := Fill(t, st, a, "old")
	both, err := credential.NewSealer(b, a)
	ok(t, err)
	eng := credential.NewEngine(st, both)
	newTOTP := []byte("totp-value-changed")
	rotated := false
	is := &interferingStore{Store: st, before: func(what string) error {
		switch {
		case what == r.Plain:
			// A person sets the credential between the read and the write.
			_, err := eng.PutInline(ctx, credential.Identity{TenantID: Tenant, Scope: "tenant", Name: r.Plain}, "changed-by-a-person", nil, nil, nil)
			return err
		case what == r.Bound:
			// Another one is deleted. It must not come back.
			_, err := st.CredentialDefDelete(ctx, Tenant, "user", r.Subject, r.Bound)
			return err
		case what == r.Crypto && !rotated:
			// A key rotation adds a version and keeps the old envelopes.
			rotated = true
			_, err := eng.RotateCryptoKey(ctx, credential.Identity{TenantID: Tenant, Scope: "user", ScopeID: r.Subject, Name: r.Crypto}, bytes.Repeat([]byte("3"), 32))
			return err
		case what == keyrotation.StoreTOTPSecrets:
			sealed, err := password.SealTOTP(both, Tenant, r.Subject, newTOTP)
			if err != nil {
				return err
			}
			return st.UserTOTPPut(ctx, store.UserTOTPRow{TenantID: Tenant, Subject: r.Subject, Sealed: sealed, CreatedAt: time.Now(), ConfirmedAt: time.Now()})
		}
		return nil
	}}
	keys := Keys(t, b, a)
	done := reseal(t, is, keys, true)
	if got := result(done, keyrotation.StoreCredentials); got.Busy != 0 || got.Unopened != 0 {
		t.Errorf("credentials: %+v, want every lost write settled by a later pass", got)
	}
	if v, _, err := eng.Resolve(ctx, Tenant, "", r.Subject, r.Plain); err != nil || v.Value != "changed-by-a-person" {
		t.Errorf("the person's new value was lost (err %v)", err)
	}
	var gone *store.ErrNotFound
	if _, err := st.CredentialDefGet(ctx, Tenant, "user", r.Subject, r.Bound); !errors.As(err, &gone) {
		t.Errorf("a deleted credential is back (err %v)", err)
	}
	crypto, err := st.CredentialDefGet(ctx, Tenant, "user", r.Subject, r.Crypto)
	ok(t, err)
	if ids, _ := credential.RowKeyIDs(crypto); len(ids) != 3 {
		t.Errorf("the crypto key has %d versions, want the 3 the rotation left", len(ids))
	}
	totp, err := st.UserTOTPGet(ctx, Tenant, r.Subject)
	ok(t, err)
	if got, err := password.OpenTOTP(both, Tenant, r.Subject, totp.Sealed); err != nil || !bytes.Equal(got, newTOTP) {
		t.Errorf("the new authenticator secret was lost (err %v)", err)
	}
	if s := survey(t, st, keys); s.SealedRows(keyrotation.ClassPrevious) != 0 {
		t.Errorf("%d rows left under the previous key", s.SealedRows(keyrotation.ClassPrevious))
	}
}

func testResealLeavesWhatDoesNotOpen(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := Key('a'), Key('b')
	r := Fill(t, st, a, "old")
	// The bound credential's value copied under the plain one's name, and one
	// version of the crypto key damaged.
	bound, err := st.CredentialDefGet(ctx, Tenant, "user", r.Subject, r.Bound)
	ok(t, err)
	var stolen map[string]any
	ok(t, json.Unmarshal(bound.Definition, &stolen))
	putDefinition(t, st, r.Plain, func(d map[string]any) { d["value"] = stolen["value"] })
	putDefinition(t, st, r.Crypto, func(d map[string]any) {
		d["versions"].([]any)[1].(map[string]any)["value"].(map[string]any)["ciphertext"] = "AAAA"
	})
	get := func(scope, scopeID, name string) string {
		row, err := st.CredentialDefGet(ctx, Tenant, scope, scopeID, name)
		ok(t, err)
		return string(row.Definition)
	}
	plain, before := get("tenant", "", r.Plain), versionValues(t, get("user", r.Subject, r.Crypto))
	done := reseal(t, st, Keys(t, b, a), true)
	if got := result(done, keyrotation.StoreCredentials); got.Unopened != 2 || got.Moved != SealedRows[keyrotation.StoreCredentials]-2 {
		t.Errorf("credentials: %+v, want 2 unopened and the rest moved", got)
	}
	if get("tenant", "", r.Plain) != plain {
		t.Error("a row that does not open was rewritten")
	}
	// The crypto key's good version moved, the damaged one is as it was and,
	// being in use, still holds the old key.
	after := versionValues(t, get("user", r.Subject, r.Crypto))
	if after[0] == before[0] || after[1] != before[1] {
		t.Errorf("versions moved: %v and %v, want only the first", after[0] != before[0], after[1] != before[1])
	}
	want := []keyrotation.UnopenedVersion{{Tenant: Tenant, Scope: "user", ScopeID: r.Subject, Name: r.Crypto, Version: 2}}
	if got := result(done, keyrotation.StoreCredentials).Versions; !slices.Equal(got, want) {
		t.Errorf("versions that do not open = %+v, want %+v", got, want)
	}
	if s := survey(t, st, Keys(t, b, a)); !slices.Contains(s.Needs, keyrotation.NeedReseal) {
		t.Errorf("needs = %v, want reseal: a version in use names the old key", s.Needs)
	}
}

// versionValues returns the sealed value of each version of a crypto key's
// definition, as text.
func versionValues(t *testing.T, def string) []string {
	t.Helper()
	var d struct {
		Versions []struct{ Value credential.Sealed }
	}
	ok(t, json.Unmarshal([]byte(def), &d))
	var out []string
	for _, v := range d.Versions {
		b, err := json.Marshal(v.Value)
		ok(t, err)
		out = append(out, string(b))
	}
	return out
}

// A retired version that no key opens, whether its key was lost two rotations
// ago or its bytes are damaged, does not keep the rest of the key back.
func testResealIsNotHeldByARetiredVersion(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := Key('a'), Key('b')
	for name, spoil := range map[string]func(value map[string]any){
		"its key is lost": func(v map[string]any) { v["key_id"] = "00000000000000ff" },
		"it is damaged":   func(v map[string]any) { v["ciphertext"] = "AAAA" },
	} {
		r := Fill(t, st, a, strings.ReplaceAll(name, " ", "-"))
		putDefinition(t, st, r.Crypto, func(d map[string]any) {
			spoil(d["versions"].([]any)[0].(map[string]any)["value"].(map[string]any))
			d["min_version"] = 2
		})
		get := func() []string {
			row, err := st.CredentialDefGet(ctx, Tenant, "user", r.Subject, r.Crypto)
			ok(t, err)
			return versionValues(t, string(row.Definition))
		}
		before := get()
		keys := Keys(t, b, a)
		got := result(reseal(t, st, keys, true), keyrotation.StoreCredentials)
		want := []keyrotation.UnopenedVersion{{Tenant: Tenant, Scope: "user", ScopeID: r.Subject, Name: r.Crypto, Version: 1, Retired: true}}
		if got.Moved != SealedRows[keyrotation.StoreCredentials] || got.Unopened != 0 || !slices.Contains(got.Versions, want[0]) {
			t.Errorf("%s: %+v, want every row moved and %+v named", name, got, want)
		}
		if after := get(); after[0] != before[0] || after[1] == before[1] {
			t.Errorf("%s: want the second version moved and the first as it was", name)
		}
		if s := survey(t, st, keys); slices.Contains(s.Needs, keyrotation.NeedReseal) || s.Retired.Previous+s.Retired.Other == 0 {
			t.Errorf("%s: needs = %v, retired = %+v, want the rotation done and the version still reported", name, s.Needs, s.Retired)
		}
		sealer, err := credential.NewSealer(b, "")
		ok(t, err)
		k, _, err := credential.NewEngine(st, sealer).ResolveCryptoKey(ctx, Tenant, "", r.Subject, r.Crypto, credential.Scopes{User: true})
		if err != nil || !bytes.Equal(k.Versions[2], r.V2) {
			t.Errorf("%s: the key does not work under the new key alone: %v", name, err)
		}
	}
}

func testResealLeavesAnOAuthCredentialInUse(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := Key('a'), Key('b')
	r := Fill(t, st, a, "old")
	lease := func(until time.Time) func(map[string]any) {
		return func(d map[string]any) {
			d["lease"] = map[string]any{"holder": "replica-2", "purpose": "refresh", "until": until}
		}
	}
	row := func() credentialdef.Row {
		c, err := st.CredentialDefGet(ctx, Tenant, "user", r.Subject, r.OAuth)
		ok(t, err)
		return c
	}
	sealer, err := credential.NewSealer(b, a)
	ok(t, err)
	putDefinition(t, st, r.OAuth, lease(time.Now().Add(time.Minute)))
	if _, _, err := sealer.ResealRow(row(), time.Now()); !errors.Is(err, credential.ErrOAuthBusy) {
		t.Fatalf("a credential being refreshed: err = %v, want ErrOAuthBusy", err)
	}
	// The plan counts it, and does not wait for it.
	if got := result(reseal(t, st, Keys(t, b, a), false), keyrotation.StoreCredentials); got.Busy != 1 {
		t.Errorf("credentials: %+v, want 1 in use", got)
	}
	// A lease a stopped replica left behind does not hold it for good.
	putDefinition(t, st, r.OAuth, lease(time.Now().Add(-time.Hour)))
	reseal(t, st, Keys(t, b, a), true)
	Opens(t, st, b, r)
}

// Damage makes an ordinary credential's value one that names its key and does
// not open under it.
func Damage(t *testing.T, st store.Store, name string) {
	t.Helper()
	putDefinition(t, st, name, func(d map[string]any) { d["value"].(map[string]any)["ciphertext"] = "AAAA" })
}
