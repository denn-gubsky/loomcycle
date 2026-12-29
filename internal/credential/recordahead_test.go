package credential

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/credential/oauthtest"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func storedRows(t *testing.T, e *Engine) string {
	t.Helper()
	rows, err := e.store.(store.CredentialDefStore).CredentialDefListAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Whatever changes a credential tells WithRecordAhead first, and makes no
// change when it answers with an error.
func TestEngine_AnUnrecordedChangeIsNotMade(t *testing.T) {
	h := newOAuthHarness(t)
	e := h.e
	e.SetHoldsAgent(func(_ context.Context, _, _ string, w Writer) (bool, error) { return w.Subject != "gone", nil })
	own := Identity{TenantID: "t", Scope: "agent", ScopeID: "helper", Name: "own"}
	theirs := Identity{TenantID: "t", Scope: "agent", ScopeID: "helper", Name: "theirs"}
	placed := Identity{TenantID: "t", Scope: "user", ScopeID: "ana", Name: "forge"}
	docs := Identity{TenantID: "t", Scope: "tenant", Name: "docs"}
	mat := []byte("key-material-0123456789")
	mustPutKey(t, e, tenantKey("export"), "hmac-sha256", string(mat))
	blob, err := e.ExportCryptoKey(context.Background(), tenantKey("export"), "a long enough passphrase")
	if err != nil {
		t.Fatal(err)
	}
	put := func(id Identity, v string, w *Writer) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := e.PutInlineUnplaced(ctx, id, v, nil, nil, nil, nil, w)
			return err
		}
	}
	del := func(id Identity) func(context.Context) error {
		return func(ctx context.Context) error { _, _, err := e.Delete(ctx, id); return err }
	}
	delPlaced := func(id Identity) func(context.Context) error {
		return func(ctx context.Context) error { _, _, err := e.DeletePlaced(ctx, id); return err }
	}
	cfg := OAuthConfig{Resource: h.f.Resource(), Client: OAuthClientConfig{Registration: OAuthRegistrationDynamic, TokenEndpointAuth: OAuthAuthNone}}
	for _, step := range []struct {
		name string
		do   func(context.Context) error
		want func(Meta) bool
	}{
		{"store", put(own, "v1", nil), func(m Meta) bool { return m.Name == "own" && !m.Replaced }},
		{"replace", put(own, "v2", nil), func(m Meta) bool { return m.Replaced && m.ReplacedPlacement == "" }},
		{"lend", func(ctx context.Context) error {
			_, err := e.SetLendTo(ctx, own, []string{"child"}, "", nil)
			return err
		}, func(m Meta) bool { return slices.Equal(m.LendTo, []string{"child"}) }},
		{"delete", del(own), func(m Meta) bool { return m.Name == "own" && m.PlacedBy == "" }},
		{"place", func(ctx context.Context) error {
			_, err := e.PlaceInline(ctx, placed, "v", nil, placedURLs(), nil, "op")
			return err
		}, func(m Meta) bool { return m.PlacedBy == "op" }},
		{"take over", putOver(e, placed), func(m Meta) bool { return m.PlacedBy == "" && m.ReplacedPlacement == "op" }},
		{"store as a holder who then goes", put(theirs, "v", &Writer{TenantID: "t", Subject: "gone"}), func(m Meta) bool { return m.Name == "theirs" }},
		{"clear a former holder's", delPlaced(theirs), func(m Meta) bool { return m.Name == "theirs" && m.PlacedBy == "" }},
		{"make a key", func(ctx context.Context) error {
			_, err := e.PutCryptoKey(ctx, tenantKey("k"), "hmac-sha256", mat, nil)
			return err
		}, func(m Meta) bool { return m.KeyType == "hmac-sha256" && m.CurrentVersion == 1 }},
		{"rotate it", func(ctx context.Context) error {
			_, err := e.RotateCryptoKey(ctx, tenantKey("k"), mat)
			return err
		}, func(m Meta) bool { return m.CurrentVersion == 2 }},
		{"retire a version", func(ctx context.Context) error {
			_, err := e.SetCryptoMinVersion(ctx, tenantKey("k"), 3)
			return err
		}, func(m Meta) bool { return m.MinVersion == 3 }},
		{"delete a version", func(ctx context.Context) error {
			_, err := e.DeleteCryptoKeyVersion(ctx, tenantKey("k"), 1)
			return err
		}, func(m Meta) bool { return len(m.Versions) == 1 }},
		{"delete the key", del(tenantKey("k")), func(m Meta) bool { return m.Usage == UsageCrypto }},
		{"import a key", func(ctx context.Context) error {
			_, err := e.ImportCryptoKey(ctx, Identity{TenantID: "t2", Scope: "tenant", Name: "export"}, blob, "a long enough passphrase")
			return err
		}, func(m Meta) bool { return m.KeyType == "hmac-sha256" }},
		{"name a KMS key", func(ctx context.Context) error {
			_, err := e.PutExternalCryptoKey(ctx, tenantKey("kms"), "hmac-sha256", ExternalKey{Kind: "vault", Ref: []byte(`{}`)}, nil)
			return err
		}, func(m Meta) bool { return m.KeyBackend == "vault" }},
		{"make an OAuth credential", func(ctx context.Context) error {
			_, err := e.PutOAuth(ctx, docs, cfg, nil, "")
			return err
		}, func(m Meta) bool { return m.Usage == UsageOAuth }},
		{"connect it", func(ctx context.Context) error {
			_, err := h.m.ConnectStart(ctx, docs, OAuthConnectRequest{})
			h.awaitPoller(t, docs)
			return err
		}, func(m Meta) bool { return m.OAuth.Config.Client.Flow == OAuthFlowDevice }},
		{"disconnect it", func(ctx context.Context) error {
			_, err := h.m.Disconnect(ctx, docs)
			return err
		}, func(m Meta) bool { return m.OAuth.Status.State == OAuthConnected }},
	} {
		before := storedRows(t, e)
		down := errors.New("no record")
		if err := step.do(WithRecordAhead(context.Background(), func(Meta) error { return down })); !errors.Is(err, down) {
			t.Errorf("%s with no record = %v, want that error", step.name, err)
		}
		if storedRows(t, e) != before {
			t.Fatalf("%s: made with no record", step.name)
		}
		var told []Meta
		if err := step.do(WithRecordAhead(context.Background(), func(m Meta) error {
			if storedRows(t, e) != before {
				t.Errorf("%s: told after the change", step.name)
			}
			told = append(told, m)
			return nil
		})); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if len(told) != 1 || !step.want(told[0]) || told[0].Definition != nil {
			t.Errorf("%s: told of %+v", step.name, told)
		}
		if storedRows(t, e) == before {
			t.Errorf("%s: changed nothing", step.name)
		}
	}
}

func putOver(e *Engine, id Identity) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := e.PutInline(ctx, id, "hers", nil, nil, nil)
		return err
	}
}

// A refused change, and one that changes nothing, is not announced.
func TestEngine_ARefusedChangeIsNotRecordedAhead(t *testing.T) {
	e := newEngine(t, testKey(1))
	placed := Identity{TenantID: "t", Scope: "agent", ScopeID: "helper", Name: "forge"}
	if _, err := e.PlaceInline(context.Background(), placed, "v", nil, placedURLs(), nil, "op"); err != nil {
		t.Fatal(err)
	}
	mustPutKey(t, e, tenantKey("k"), "hmac-sha256", "key-material")
	ctx := WithRecordAhead(context.Background(), func(m Meta) error {
		t.Errorf("told of a change to %q", m.Name)
		return nil
	})
	_, _, _ = e.DeleteUnplaced(ctx, placed)
	_, _ = e.PutInlineUnplaced(ctx, placed, "v", nil, nil, nil, nil, nil)
	_, _ = e.SetLendTo(ctx, placed, []string{"child"}, "", nil)
	_, _ = e.PlaceInline(ctx, placed, "v", nil, placedURLs(), nil, "another")
	_, _, _ = e.Delete(ctx, tenantKey("k"))
	_, _, _ = e.Delete(ctx, tenantKey("missing"))
	_, _ = e.SetCryptoMinVersion(ctx, tenantKey("k"), 1)
	_, _ = e.PutCryptoKey(ctx, tenantKey("k"), "hmac-sha256", []byte("m"), nil)
}

// The grant is revoked at the authorization server only once the delete it
// belongs to is recorded.
func TestOAuthRevokeBeforeDelete_AnUnrecordedDeleteRevokesNothing(t *testing.T) {
	h := newOAuthHarness(t)
	id := Identity{TenantID: "t", Scope: "tenant", Name: "docs"}
	h.connect(t, id)
	down := errors.New("no record")
	if _, err := h.m.RevokeBeforeDelete(WithRecordAhead(context.Background(), func(Meta) error { return down }), id); !errors.Is(err, down) {
		t.Errorf("err = %v, want the record's", err)
	}
	h.f.Set(func(f *oauthtest.Server) {
		if len(f.Revoked) != 0 {
			t.Errorf("revoked %d tokens with no record", len(f.Revoked))
		}
	})
}

// lendFixture is a value an operator stored for lendParent, lent to lendChild
// by lender.
func lendFixture(t *testing.T, e *Engine, lender *Writer) {
	t.Helper()
	ctx := context.Background()
	if _, err := e.PutInline(ctx, parentForge(), "op-value", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SetLendTo(ctx, parentForge(), []string{lendChild}, "", lender); err != nil {
		t.Fatal(err)
	}
}

// A lend a member set as the agent's holder lasts as long as the hold, on a
// value an operator stored too. The value itself is untouched by that.
func TestLend_AFormerHoldersLendIsRefused(t *testing.T) {
	alice := &Writer{TenantID: "t", Subject: "alice"}
	for name, tc := range map[string]struct {
		lender *Writer
		holds  bool
		fault  error
		want   error
		marked bool
	}{
		"the holder's":                   {lender: alice, holds: true},
		"a former holder's":              {lender: alice, want: ErrLendUnavailable, marked: true},
		"one whose holder is not read":   {lender: alice, fault: errors.New("store down"), want: ErrHolderUnknown},
		"an operator's, whoever holds":   {},
		"an erased member's, held or no": {lender: &Writer{TenantID: "t"}, want: ErrLendUnavailable, marked: true},
	} {
		e, _ := lendEngine(t)
		e.SetHoldsAgent(func(_ context.Context, _, _ string, w Writer) (bool, error) {
			return tc.holds && w == *alice, tc.fault
		})
		lendFixture(t, e, tc.lender)
		res, _, err := e.ResolveFor(childCtx("forge"), "t", lendChild, "", "forge", lendTarget)
		if !errors.Is(err, tc.want) || (tc.want == nil) != (res.Value == "op-value") || tc.want != nil && !HeldButUnusable(err) {
			t.Errorf("%s: the child gets %q (%v), want %v", name, res.Value, err, tc.want)
		}
		m, err := e.Get(context.Background(), parentForge())
		if err != nil || m.LendFormerHolder != tc.marked || m.FormerHolder || m.HolderErr != nil {
			t.Errorf("%s: get = lend_former_holder %v, former_holder %v, %v (%v), want marked %v", name, m.LendFormerHolder, m.FormerHolder, m.HolderErr, err, tc.marked)
		}
		if res, _, err := e.ResolveFor(netguard.WithPinnable(context.Background()), "t", lendParent, "", "forge", lendTarget); err != nil || res.Value != "op-value" {
			t.Errorf("%s: the agent's own run gets %q (%v)", name, res.Value, err)
		}
	}
}

// Whom a member lent an operator's value to does not pass to another writer's
// value; an operator's own lend is kept as before.
func TestLend_ARotationKeepsAMembersLendOnlyForThatMember(t *testing.T) {
	alice, bob := &Writer{TenantID: "t", Subject: "alice"}, &Writer{TenantID: "t", Subject: "bob"}
	for name, tc := range map[string]struct {
		lender, next *Writer
		kept         bool
	}{
		"her own rotation":             {alice, alice, true},
		"another member's":             {alice, bob, false},
		"an operator's":                {alice, nil, false},
		"a member's, operator's lend":  {nil, alice, true},
		"an operator's, operator lend": {nil, nil, true},
	} {
		e, _ := lendEngine(t)
		e.SetHoldsAgent(func(context.Context, string, string, Writer) (bool, error) { return true, nil })
		lendFixture(t, e, tc.lender)
		m, err := e.PutInlineUnplaced(context.Background(), parentForge(), "v2", nil, nil, nil, nil, tc.next)
		if err != nil || (len(m.LendTo) == 1) != tc.kept {
			t.Errorf("%s: lend_to = %v (%v), want kept %v", name, m.LendTo, err, tc.kept)
		}
		row, err := e.stored(context.Background(), parentForge())
		if err != nil {
			t.Fatal(err)
		}
		var want *Writer
		if tc.kept {
			want = tc.lender
		}
		if got := lenderOf(row.Definition); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: lent_by = %+v, want %+v", name, got, want)
		}
	}
}

// raceStore runs before right ahead of one conditional replace, and fails
// every read after the first when blind.
type raceStore struct {
	Store
	before func()
	blind  bool
	reads  int
}

func (s *raceStore) CredentialDefGet(ctx context.Context, tenantID, scope, scopeID, name string) (credentialdef.Row, error) {
	if s.reads++; s.blind && s.reads > 1 {
		return credentialdef.Row{}, errors.New("store down")
	}
	return s.Store.CredentialDefGet(ctx, tenantID, scope, scopeID, name)
}

func (s *raceStore) CredentialDefReplace(ctx context.Context, row, prev credentialdef.Row) (credentialdef.Row, bool, error) {
	if f := s.before; f != nil {
		s.before = nil
		f()
	}
	return s.Store.CredentialDefReplace(ctx, row, prev)
}

func (s *raceStore) CredentialDefPutIf(ctx context.Context, row credentialdef.Row, prev json.RawMessage) (credentialdef.Row, bool, error) {
	if f := s.before; f != nil {
		s.before = nil
		f()
	}
	return s.Store.CredentialDefPutIf(ctx, row, prev)
}

// A write that ends a lend says whom it was lent to and who had set it.
func TestLend_AWriteThatDropsALendNamesIt(t *testing.T) {
	alice := &Writer{TenantID: "t", Subject: "alice"}
	for name, tc := range map[string]struct {
		setter *Writer
		lendTo *[]string
		want   []string
		by     *Writer
	}{
		"a member's, not named again":     {setter: alice, want: []string{"child"}, by: alice},
		"a member's, named again":         {setter: alice, lendTo: &[]string{"other"}},
		"an operator's, kept":             {},
		"an operator's, taken explicitly": {lendTo: &[]string{}, want: []string{"child"}},
	} {
		e := newEngine(t, testKey(1))
		id := Identity{TenantID: "t", Scope: "agent", ScopeID: "helper", Name: "forge"}
		if _, err := e.PutInline(context.Background(), id, "v1", nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := e.SetLendTo(context.Background(), id, []string{"child"}, "", tc.setter); err != nil {
			t.Fatal(err)
		}
		var told Meta
		m, err := e.PutInlineLendTo(WithRecordAhead(context.Background(), func(m Meta) error { told = m; return nil }), id, "v2", nil, nil, nil, tc.lendTo)
		for what, got := range map[string]Meta{"told": told, "answered": m} {
			if err != nil || !slices.Equal(got.DroppedLend, tc.want) || (got.DroppedLender == nil) != (tc.by == nil) || (tc.by != nil && *got.DroppedLender != *tc.by) {
				t.Errorf("%s: %s dropped %v by %+v (%v), want %v by %+v", name, what, got.DroppedLend, got.DroppedLender, err, tc.want, tc.by)
			}
		}
	}
}

// Two replicas retire the same version: the one that comes second announced a
// change, and says that it made none.
func TestCryptoKey_AMinVersionAnotherReplicaSetIsUnchanged(t *testing.T) {
	e := newEngine(t, testKey(1))
	mustPutKey(t, e, tenantKey("k"), "hmac-sha256", "key-material")
	rs := &raceStore{Store: e.store}
	racing := NewEngine(rs, e.sealer)
	rs.before = func() {
		if m, err := e.SetCryptoMinVersion(context.Background(), tenantKey("k"), 2); err != nil || m.Unchanged {
			t.Errorf("the first = unchanged %v (%v), want changed", m.Unchanged, err)
		}
	}
	told := 0
	m, err := racing.SetCryptoMinVersion(WithRecordAhead(context.Background(), func(Meta) error { told++; return nil }), tenantKey("k"), 2)
	if err != nil || !m.Unchanged || m.MinVersion != 2 || told != 1 {
		t.Errorf("the second = %+v (%v), told %d times, want it unchanged and told once", m, err, told)
	}
}

// A key leaves only once that is recorded.
func TestExportCryptoKey_IsNotDoneUnrecorded(t *testing.T) {
	e := newEngine(t, testKey(1))
	mustPutKey(t, e, tenantKey("k"), "hmac-sha256", "key-material")
	down := errors.New("no record")
	blob, err := e.ExportCryptoKey(WithRecordAhead(context.Background(), func(m Meta) error {
		if m.Name != "k" || m.KeyType != "hmac-sha256" {
			t.Errorf("told of %+v", m)
		}
		return down
	}), tenantKey("k"), "a long enough passphrase")
	if blob != "" || !errors.Is(err, down) {
		t.Errorf("export with no record = %d bytes (%v), want nothing", len(blob), err)
	}
}

// SetLendTo is decided on the whole row: a value another replica stored in
// between is not lent by a decision about the one before it.
func TestLend_SetLendToOverAConcurrentWriteKeepsTheNewValue(t *testing.T) {
	e, _ := lendEngine(t)
	ctx := context.Background()
	rs := &raceStore{Store: e.store}
	other := NewEngine(e.store, e.sealer)
	racing := NewEngine(rs, e.sealer)
	rs.before = func() {
		if _, err := other.PutInline(ctx, parentForge(), "newer", nil, nil, nil); err != nil {
			t.Error(err)
		}
	}
	if m, err := racing.SetLendTo(ctx, parentForge(), []string{"x/other"}, "", nil); err != nil || !slices.Equal(m.LendTo, []string{"x/other"}) {
		t.Fatalf("SetLendTo = %+v (%v)", m.LendTo, err)
	}
	if res, _, err := other.ResolveFor(netguard.WithPinnable(ctx), "t", lendParent, "", "forge", lendTarget); err != nil || res.Value != "newer" {
		t.Errorf("the value = %q (%v), want the other replica's", res.Value, err)
	}
	// And when that write made it an operator's placement, it is refused.
	rs.before = func() {
		if _, _, err := other.Delete(ctx, parentForge()); err != nil {
			t.Error(err)
		}
		if _, err := other.PlaceInline(ctx, parentForge(), "placed", nil, placedURLs(), nil, "op"); err != nil {
			t.Error(err)
		}
	}
	if _, err := racing.SetLendTo(ctx, parentForge(), []string{lendChild}, "", nil); !errors.Is(err, ErrLendToNotOwner) {
		t.Errorf("SetLendTo over a placement made meanwhile = %v, want ErrLendToNotOwner", err)
	}
}

// What SetLendTo answers is what it wrote, so a read that fails after it does
// not lose the change's answer.
func TestLend_SetLendToAnswersFromWhatItWrote(t *testing.T) {
	e, _ := lendEngine(t)
	blind := NewEngine(&raceStore{Store: e.store, blind: true}, e.sealer)
	m, err := blind.SetLendTo(context.Background(), parentForge(), []string{"x/other"}, "", nil)
	if err != nil || !slices.Equal(m.LendTo, []string{"x/other"}) || m.Name != "forge" {
		t.Errorf("SetLendTo = %+v (%v), want what it wrote", m, err)
	}
}

// A field a later release added to the stored credential survives a change of
// its lend.
func TestLend_SetLendToKeepsFieldsItDoesNotKnow(t *testing.T) {
	e, _ := lendEngine(t)
	ctx := context.Background()
	row, err := e.stored(ctx, parentForge())
	if err != nil {
		t.Fatal(err)
	}
	def, err := withLender(append([]byte(`{"a_later_field":1,`), row.Definition[1:]...), nil)
	if err != nil {
		t.Fatal(err)
	}
	row.Definition = def
	if _, err := putRaw(ctx, e, *row); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SetLendTo(ctx, parentForge(), []string{"x/other"}, "", &Writer{TenantID: "t", Subject: "alice"}); err != nil {
		t.Fatal(err)
	}
	if row, err = e.stored(ctx, parentForge()); err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(row.Definition, &got); err != nil || string(got["a_later_field"]) != "1" || len(got["lent_by"]) == 0 {
		t.Errorf("definition = %s (%v), want the later field and lent_by", row.Definition, err)
	}
}
