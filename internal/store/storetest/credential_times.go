package storetest

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// sameTimes fails unless wrote carries exactly the times read does, as
// instants and as the RFC 3339 text a client gets and compares.
func sameTimes(t *testing.T, what string, wrote, read credentialdef.Row) {
	t.Helper()
	check := func(field string, w, r time.Time) {
		t.Helper()
		ws, rs := w.Format(time.RFC3339Nano), r.Format(time.RFC3339Nano)
		if !w.Equal(r) || ws != rs {
			t.Errorf("%s: the write answered %s %s, the next read %s", what, field, ws, rs)
		}
	}
	check("created_at", wrote.CreatedAt, read.CreatedAt)
	check("updated_at", wrote.UpdatedAt, read.UpdatedAt)
	switch {
	case wrote.ExpiresAt != nil && read.ExpiresAt != nil:
		check("expires_at", *wrote.ExpiresAt, *read.ExpiresAt)
	case wrote.ExpiresAt != read.ExpiresAt:
		t.Errorf("%s: the write answered expires_at %v, the next read %v", what, wrote.ExpiresAt, read.ExpiresAt)
	}
}

// Each conditional write answers the times the row now has, as the next read
// gives them: a new row's, and an existing one's with its created_at kept.
func testCredentialDefWritesAnswerTheStoredTimes(t *testing.T, s store.Store) {
	ctx := context.Background()
	read := func() credentialdef.Row {
		t.Helper()
		r, err := s.CredentialDefGet(ctx, "t", "tenant", "", "timed")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// Nanoseconds that Postgres cannot keep.
	exp := time.Now().Add(time.Hour).Truncate(time.Second).Add(123456789).UTC()
	sent := exp
	row := func(value string, expires *time.Time) credentialdef.Row {
		r := mkCredentialDef("t", "tenant", "", "timed", value)
		r.ExpiresAt = expires
		return r
	}

	wrote, ok, err := s.CredentialDefInsert(ctx, row("v1", &exp))
	if err != nil || !ok {
		t.Fatalf("insert: ok=%v err=%v, want written", ok, err)
	}
	inserted := read()
	sameTimes(t, "insert", wrote, inserted)

	wrote, ok, err = s.CredentialDefReplace(ctx, row("v2", nil), inserted)
	if err != nil || !ok {
		t.Fatalf("replace: ok=%v err=%v, want written", ok, err)
	}
	replaced := read()
	sameTimes(t, "replace", wrote, replaced)

	wrote, ok, err = s.CredentialDefPutIf(ctx, row("v3", &exp), replaced.Definition)
	if err != nil || !ok {
		t.Fatalf("put if: ok=%v err=%v, want written", ok, err)
	}
	last := read()
	sameTimes(t, "put if", wrote, last)

	if !last.CreatedAt.Equal(inserted.CreatedAt) || !last.UpdatedAt.After(inserted.UpdatedAt) {
		t.Errorf("created %v updated %v after two changes, first written %v", last.CreatedAt, last.UpdatedAt, inserted.CreatedAt)
	}
	if exp != sent {
		t.Errorf("a write changed the caller's expires_at to %v", exp)
	}
}

// Every credential write of the engine answers the times the next read gives:
// a client may keep the updated_at of its own write to tell whether the
// stored credential is still the one it wrote. Run over a real store of each
// backend, since what is kept of a time differs (Postgres: microseconds).
func testCredentialDefEngineWritesAnswerTheStoredTimes(t *testing.T, s store.Store) {
	ctx := context.Background()
	sealer, err := credential.NewSealer(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)), "")
	if err != nil {
		t.Fatal(err)
	}
	e := credential.NewEngine(s, sealer)
	// Nanoseconds that Postgres cannot keep.
	exp := time.Now().Add(time.Hour).Truncate(time.Second).Add(123456789).UTC()
	urls := []string{"https://api.example.test/"}
	secret := credential.Identity{TenantID: "times", Scope: "tenant", Name: "secret"}
	placed := credential.Identity{TenantID: "times", Scope: "agent", ScopeID: "x", Name: "placed"}
	lent := credential.Identity{TenantID: "times", Scope: "agent", ScopeID: "x", Name: "lent"}
	member := &credential.Writer{TenantID: "times", Subject: "ana"}
	key := credential.Identity{TenantID: "times", Scope: "tenant", Name: "key"}
	imported := credential.Identity{TenantID: "times-2", Scope: "tenant", Name: "key"}
	external := credential.Identity{TenantID: "times", Scope: "tenant", Name: "external"}
	oauth := credential.Identity{TenantID: "times", Scope: "tenant", Name: "oauth"}
	put := func(value string, expires *time.Time) func() (credential.Meta, error) {
		return func() (credential.Meta, error) { return e.PutInline(ctx, secret, value, expires, nil, nil) }
	}
	place := func(value string) func() (credential.Meta, error) {
		return func() (credential.Meta, error) {
			return e.PlaceInline(ctx, placed, value, &exp, &urls, nil, "op")
		}
	}
	for _, w := range []struct {
		what  string
		id    credential.Identity
		write func() (credential.Meta, error)
	}{
		{"create", secret, put("v1", &exp)},
		{"replace", secret, put("v2", nil)},
		{"place", placed, place("v1")},
		{"place again", placed, place("v2")},
		{"lend", placed, func() (credential.Meta, error) { return e.SetLendTo(ctx, placed, []string{"x/child"}, "op", nil) }},
		{"write with a lend", lent, func() (credential.Meta, error) {
			return e.PutInlineUnplaced(ctx, lent, "v1", &exp, nil, nil, &[]string{"x/child"}, member)
		}},
		{"change a member's lend", lent, func() (credential.Meta, error) {
			return e.SetLendTo(ctx, lent, []string{"x/child", "x/other"}, "", member)
		}},
		{"rotate, dropping the lend", lent, func() (credential.Meta, error) {
			m, err := e.PutInline(ctx, lent, "v2", nil, nil, nil)
			if !m.Replaced || len(m.DroppedLend) != 2 {
				t.Errorf("the rotation answers replaced %v, dropped lend %v; want both", m.Replaced, m.DroppedLend)
			}
			return m, err
		}},
		{"create a crypto key", key, func() (credential.Meta, error) {
			return e.PutCryptoKey(ctx, key, "hmac-sha256", []byte("first"), &exp)
		}},
		{"rotate a crypto key", key, func() (credential.Meta, error) { return e.RotateCryptoKey(ctx, key, []byte("second")) }},
		{"raise min_version", key, func() (credential.Meta, error) { return e.SetCryptoMinVersion(ctx, key, 2) }},
		{"delete a key version", key, func() (credential.Meta, error) { return e.DeleteCryptoKeyVersion(ctx, key, 1) }},
		{"import a crypto key", imported, func() (credential.Meta, error) {
			const passphrase = "a long enough passphrase"
			blob, err := e.ExportCryptoKey(ctx, key, passphrase)
			if err != nil {
				return credential.Meta{}, err
			}
			return e.ImportCryptoKey(ctx, imported, blob, passphrase)
		}},
		{"create a key a KMS holds", external, func() (credential.Meta, error) {
			return e.PutExternalCryptoKey(ctx, external, "aes-256-gcm", credential.ExternalKey{Kind: "vault", Ref: []byte(`{}`)}, &exp)
		}},
		{"create an OAuth credential", oauth, func() (credential.Meta, error) {
			return e.PutOAuth(ctx, oauth, credential.OAuthConfig{Resource: "https://docs.example.test/mcp",
				Client: credential.OAuthClientConfig{Registration: credential.OAuthRegistrationDynamic, TokenEndpointAuth: credential.OAuthAuthNone}}, nil, "")
		}},
		{"disconnect it", oauth, func() (credential.Meta, error) {
			// Never connected: no server is asked.
			return credential.NewOAuthManager(e, http.DefaultClient, "replica", nil).Disconnect(ctx, oauth)
		}},
	} {
		wrote, err := w.write()
		if err != nil {
			t.Fatalf("%s: %v", w.what, err)
		}
		read, err := e.Get(ctx, w.id)
		if err != nil {
			t.Fatalf("%s: read: %v", w.what, err)
		}
		sameTimes(t, w.what, wrote.Row, read.Row)
	}
}
