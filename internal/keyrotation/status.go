// Package keyrotation says what in a database still needs
// LOOMCYCLE_SECRET_KEY_PREVIOUS, and moves the sealed values off it (RFC JE).
// An operator changes the master key by setting the new one and keeping the
// old one as previous; this package counts, per store, what is under which of
// the two, so they can tell when the old one can go. `loomcycle secrets
// status` and GET /v1/_secrets/status share that count; Reseal is `loomcycle
// secrets reseal` only.
//
// Every store that depends on the key must be counted here. census_test.go
// fails on a new use of the key until it is, for the ways of using it that it
// knows (its own comment lists them).
package keyrotation

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auditchain"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authgate/password"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The stores a status names, in the order it lists them.
const (
	StoreCredentials     = "credentials"
	StoreTOTPSecrets     = "totp_secrets"
	StoreOIDCSigningKeys = "oidc_signing_keys"
	StoreQueuedSecrets   = "queued_run_secrets"
	StoreOperatorTokens  = "operator_tokens"
	StorePasswords       = "passwords"
	StoreRecoveryCodes   = "recovery_codes"
	StoreAuditChain      = "audit_chain"
)

// Class is which key a row is under.
type Class string

const (
	// ClassCurrent: under LOOMCYCLE_SECRET_KEY.
	ClassCurrent Class = "current"
	// ClassPrevious: under LOOMCYCLE_SECRET_KEY_PREVIOUS, which it still needs.
	ClassPrevious Class = "previous"
	// ClassOther: under neither key. It already does not open or verify.
	ClassOther Class = "other"
	// ClassNotRecorded: a recovery code stored without its pepper's id.
	ClassNotRecorded Class = "not_recorded"
)

// What is left to do, in the order a status lists it.
const (
	// NeedReseal: sealed values are under the previous key.
	NeedReseal = "reseal"
	// NeedAudit: audit signatures are under the previous key.
	NeedAudit = "audit"
	// NeedPeople: tokens, passwords or recovery codes are, or may be, under
	// the previous key. Only their owners' own use of them moves them.
	NeedPeople = "people"
)

// Count is how many rows of a store are under one key.
type Count struct {
	Key Class `json:"key"`
	// KeyID is the master key's id, for a store whose rows name one.
	KeyID string `json:"key_id,omitempty"`
	Rows  int64  `json:"rows"`
}

// StoreStatus is one store's counts. A class with no rows is left out.
type StoreStatus struct {
	Store string `json:"store"`
	// Partial marks an audit chain that was sampled, not read whole.
	Partial bool    `json:"partial,omitempty"`
	Counts  []Count `json:"counts"`
}

// Rows is the store's count of one class.
func (s StoreStatus) Rows(c Class) int64 {
	var n int64
	for _, k := range s.Counts {
		if k.Key == c {
			n += k.Rows
		}
	}
	return n
}

// Status is what the stores hold under which key. It carries counts and key
// ids only: no name, hash or sealed value, because the HTTP route returns it
// as it is.
type Status struct {
	ReplicaID   string        `json:"replica_id,omitempty"`
	CurrentKey  string        `json:"current_key"`
	PreviousKey string        `json:"previous_key,omitempty"`
	Stores      []StoreStatus `json:"stores"`
	// Needs lists what was found to need the previous key: NeedReseal,
	// NeedAudit, NeedPeople. Never null.
	Needs []string `json:"needs"`
	// Audit is the detail behind the audit chain's counts. The overlap in it
	// is known only from a full read, so it stays off the route's answer.
	Audit auditchain.KeySurvey `json:"-"`
	// Retired counts the retired versions of Crypto keys apart from their
	// rows. They keep no key needed, but a key removed while it is on one
	// loses that version, so `secrets status` says so.
	Retired RetiredVersions `json:"-"`
}

// RetiredVersions counts retired versions of Crypto keys, which nothing uses
// again, by the key they name.
type RetiredVersions struct {
	Previous, Other int64
}

// Store returns the named store's counts.
func (s Status) Store(name string) StoreStatus {
	for _, st := range s.Stores {
		if st.Store == name {
			return st
		}
	}
	return StoreStatus{Store: name}
}

// Keys is the process's two master keys, as each store refers to them.
type Keys struct {
	currentID, previousID string
	currentPW, previousPW string // password pepper ids
	chain                 auditchain.ChainKeys
	tokens                auth.TokenHasher
	sealer                *credential.Sealer
}

// NewKeys builds Keys from LOOMCYCLE_SECRET_KEY and its _PREVIOUS. tokens is
// the deployment's token hasher: with an explicit pepper in force, tokens do
// not depend on the key and are not counted. A previous key equal to the
// current one is none.
func NewKeys(current, previous string, tokens auth.TokenHasher) (Keys, error) {
	k := Keys{tokens: tokens}
	cur, err := deriveIDs(current)
	if err != nil {
		return Keys{}, fmt.Errorf("LOOMCYCLE_SECRET_KEY: %w", err)
	}
	prev, err := deriveIDs(previous)
	if err != nil {
		return Keys{}, fmt.Errorf("LOOMCYCLE_SECRET_KEY_PREVIOUS: %w", err)
	}
	if prev.id == cur.id {
		prev = derived{}
	}
	if k.sealer, err = credential.NewSealer(current, previous); err != nil {
		return Keys{}, err
	}
	k.currentID, k.currentPW, k.chain.Current = cur.id, cur.pw, cur.chain
	k.previousID, k.previousPW, k.chain.Previous = prev.id, prev.pw, prev.chain
	return k, nil
}

type derived struct {
	id, pw string
	chain  []byte
}

func deriveIDs(secretKey string) (derived, error) {
	id, err := credential.KeyID(secretKey)
	if err != nil {
		return derived{}, err
	}
	pepper, err := credential.DerivePasswordPepper(secretKey)
	if err != nil {
		return derived{}, err
	}
	chain, err := credential.DeriveAuditChainKey(secretKey)
	if err != nil {
		return derived{}, err
	}
	d := derived{id: id, chain: chain}
	if len(pepper) > 0 { // no key: no hashes under it either
		h, err := password.NewHasher(pepper, nil)
		if err != nil {
			return derived{}, err
		}
		d.pw = h.PepperKID()
	}
	return d, nil
}

// CurrentID and PreviousID are the two keys' ids; "" for a key not set.
func (k Keys) CurrentID() string  { return k.currentID }
func (k Keys) PreviousID() string { return k.previousID }

func classify(id, current, previous string) Class {
	switch {
	case id == "":
		return ClassOther
	case id == current:
		return ClassCurrent
	case id == previous:
		return ClassPrevious
	default:
		return ClassOther
	}
}

// SurveyStore is what a survey reads.
type SurveyStore interface {
	store.CredentialDefStore
	store.KeyRotationStore
	store.AuditStore
}

// Survey counts every store. It writes nothing and opens no sealed value.
// With fullAudit it reads every audit row; without, it samples each chain
// and marks that store partial.
func Survey(ctx context.Context, st SurveyStore, keys Keys, fullAudit bool) (Status, error) {
	res := Status{CurrentKey: keys.currentID, PreviousKey: keys.previousID, Needs: []string{}}
	for _, step := range []struct {
		name  string
		count func(context.Context, SurveyStore, *tally) error
	}{
		{StoreCredentials, func(ctx context.Context, st SurveyStore, t *tally) error {
			return keys.countCredentials(ctx, st, t, &res.Retired)
		}},
		{StoreTOTPSecrets, keys.countTOTP},
		{StoreOIDCSigningKeys, keys.countOIDC},
		{StoreQueuedSecrets, keys.countQueued},
		{StoreOperatorTokens, keys.countTokens},
		{StorePasswords, keys.countPasswords},
		{StoreRecoveryCodes, keys.countRecoveryCodes},
	} {
		t := newTally()
		if err := step.count(ctx, st, t); err != nil {
			return Status{}, fmt.Errorf("%s: %w", step.name, err)
		}
		res.Stores = append(res.Stores, StoreStatus{Store: step.name, Counts: t.counts()})
	}

	survey := auditchain.SampleKeys
	if fullAudit {
		survey = auditchain.SurveyKeys
	}
	audit, err := survey(ctx, st, keys.chain)
	if err != nil {
		return Status{}, fmt.Errorf("%s: %w", StoreAuditChain, err)
	}
	t := newTally()
	t.add(ClassCurrent, "", audit.Current)
	t.add(ClassPrevious, "", audit.Previous)
	t.add(ClassOther, "", audit.Unknown)
	res.Stores = append(res.Stores, StoreStatus{Store: StoreAuditChain, Partial: !fullAudit, Counts: t.counts()})
	res.Audit = audit

	res.Needs = append(res.Needs, needs(res)...)
	return res, nil
}

func needs(s Status) []string {
	var out []string
	if s.SealedRows(ClassPrevious) > 0 {
		out = append(out, NeedReseal)
	}
	if s.Store(StoreAuditChain).Rows(ClassPrevious) > 0 {
		out = append(out, NeedAudit)
	}
	people := s.Store(StoreOperatorTokens).Rows(ClassPrevious) +
		s.Store(StorePasswords).Rows(ClassPrevious) + s.Store(StoreRecoveryCodes).Rows(ClassPrevious)
	// A code stored without its pepper's id may be under either key. With no
	// previous key set there is only one it can work under.
	if s.PreviousKey != "" {
		people += s.Store(StoreRecoveryCodes).Rows(ClassNotRecorded)
	}
	if people > 0 {
		out = append(out, NeedPeople)
	}
	return out
}

func (k Keys) countCredentials(ctx context.Context, st SurveyStore, t *tally, old *RetiredVersions) error {
	rows, err := st.CredentialDefListAll(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		inUse, retired := credential.RowKeyIDs(r)
		t.addSealed(k, inUse...)
		for _, id := range retired {
			switch classify(id, k.currentID, k.previousID) {
			case ClassPrevious:
				old.Previous++
			case ClassOther:
				old.Other++
			}
		}
	}
	return nil
}

func (k Keys) countTOTP(ctx context.Context, st SurveyStore, t *tally) error {
	rows, err := st.UserTOTPSealedList(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		t.addSealed(k, credential.SealedKeyID(r.Sealed))
	}
	return nil
}

func (k Keys) countOIDC(ctx context.Context, st SurveyStore, t *tally) error {
	rows, err := st.OIDCSigningKeyListAll(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		t.addSealed(k, credential.SealedKeyID(r.PrivateSealed))
	}
	return nil
}

func (k Keys) countQueued(ctx context.Context, st SurveyStore, t *tally) error {
	rows, err := st.QueuedSecretsList(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		t.addSealed(k, credential.SealedKeyID(r.Secrets))
	}
	return nil
}

func (k Keys) countTokens(ctx context.Context, st SurveyStore, t *tally) error {
	rows, err := st.OperatorTokenHashList(ctx, time.Now())
	if err != nil {
		return err
	}
	for _, r := range rows {
		if c, ok := k.tokenClass(r.TokenHash); ok {
			t.add(c, "", 1)
		}
	}
	return nil
}

// tokenClass is which key a stored token hash is under; false for one that
// does not depend on LOOMCYCLE_SECRET_KEY.
func (k Keys) tokenClass(hash string) (Class, bool) {
	if k.tokens.Source() != auth.PepperDerived {
		return "", false
	}
	switch k.tokens.Form(hash) {
	case auth.FormCurrent, auth.FormWrapped:
		return ClassCurrent, true
	case auth.FormPrevious:
		return ClassPrevious, true
	case auth.FormOtherKey:
		return ClassOther, true
	default:
		// Untagged. With LOOMCYCLE_OPERATOR_TOKEN_PEPPER kept beside the
		// key it is under that pepper; without, no key here can use it.
		return ClassOther, !k.tokens.HasLegacy()
	}
}

func (k Keys) countPasswords(ctx context.Context, st SurveyStore, t *tally) error {
	byPepper, err := st.UserCredentialPepperCounts(ctx)
	for kid, n := range byPepper {
		t.add(classify(kid, k.currentPW, k.previousPW), "", n)
	}
	return err
}

func (k Keys) countRecoveryCodes(ctx context.Context, st SurveyStore, t *tally) error {
	byPepper, err := st.UserRecoveryCodePepperCounts(ctx)
	for kid, n := range byPepper {
		t.add(k.recoveryClass(kid), "", n)
	}
	return err
}

func (k Keys) recoveryClass(kid string) Class {
	if kid == "" {
		return ClassNotRecorded
	}
	return classify(kid, k.currentPW, k.previousPW)
}

// maxOtherKeyIDs bounds the distinct unknown key ids a store lists. They
// come from the database, so a damaged one could name any number.
const maxOtherKeyIDs = 16

// keyIDRe is the only form a stored key id is repeated in. Anything else is
// counted without it, so no other text in a row reaches an output.
var keyIDRe = regexp.MustCompile(`^[0-9a-f]{16}$`)

type tallyKey struct {
	class Class
	keyID string
}

type tally struct {
	rows   map[tallyKey]int64
	others int
}

func newTally() *tally { return &tally{rows: map[tallyKey]int64{}} }

func (t *tally) add(c Class, id string, n int64) {
	if n > 0 {
		t.rows[tallyKey{c, id}] += n
	}
}

// addSealed counts one row by the key ids its sealed values name. A row with
// several is one row, counted where it matters most: it needs the previous
// key if any value does. A row with none is not counted.
func (t *tally) addSealed(k Keys, ids ...string) {
	if len(ids) == 0 {
		return
	}
	rank := map[Class]int{ClassPrevious: 0, ClassOther: 1, ClassCurrent: 2}
	id, class := ids[0], classify(ids[0], k.currentID, k.previousID)
	for _, other := range ids[1:] {
		if c := classify(other, k.currentID, k.previousID); rank[c] < rank[class] {
			id, class = other, c
		}
	}
	if class == ClassOther {
		if _, known := t.rows[tallyKey{class, id}]; !known {
			if !keyIDRe.MatchString(id) || t.others == maxOtherKeyIDs {
				id = ""
			} else {
				t.others++
			}
		}
	}
	t.add(class, id, 1)
}

func (t *tally) counts() []Count {
	out := make([]Count, 0, len(t.rows))
	for k, n := range t.rows {
		out = append(out, Count{Key: k.class, KeyID: k.keyID, Rows: n})
	}
	order := map[Class]int{ClassCurrent: 0, ClassPrevious: 1, ClassOther: 2, ClassNotRecorded: 3}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Key != b.Key {
			return order[a.Key] < order[b.Key]
		}
		return a.KeyID < b.KeyID
	})
	return out
}
