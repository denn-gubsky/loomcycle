package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// An invitation must never outlive its user: a live one left behind a delete
// would sign the invited person in as whoever is given the subject next.
// READ COMMITTED lets a plain check of the users row pass while a delete of it
// is in flight, so these tests stop each transaction at the point where the
// other one would slip through (SQLite has one writer, and no such window).

type invitationRace struct {
	t   *testing.T
	s   *Store
	ctx context.Context
	at  time.Time
	inv store.GateInvitationRow
}

func newInvitationRace(t *testing.T) invitationRace {
	t.Helper()
	fix := freshSchema(t, pgDSNFromEnv(t))
	t.Cleanup(fix.cleanup)
	s := fix.store.(*Store)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	at := time.Now().UTC().Truncate(time.Microsecond)
	r := invitationRace{t: t, s: s, ctx: ctx, at: at, inv: store.GateInvitationRow{ID: "giv-1", TenantID: "acme", Gate: "google", Issuer: "https://idp",
		EmailNorm: "a@example.com", Subject: "alice", CreatedAt: at, ExpiresAt: at.Add(time.Hour)}}
	r.addUser()
	return r
}

func (r invitationRace) addUser() {
	r.t.Helper()
	if err := r.s.UserCreate(r.ctx, store.UserRow{TenantID: "acme", Subject: "alice", AccessMode: "isolated", Status: "active", CreatedAt: r.at}); err != nil {
		r.t.Fatal(err)
	}
}

func (r invitationRace) invite() error {
	return r.s.GateInvitationCreate(r.ctx, store.GateInvitationNew{Invitation: r.inv})
}

// begin opens a transaction, runs sql in it and returns it with its pid.
func (r invitationRace) begin(sql string, args ...any) (pgx.Tx, int) {
	r.t.Helper()
	tx, err := r.s.pool.Begin(r.ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(r.ctx, sql, args...); err != nil {
		r.t.Fatal(err)
	}
	var pid int
	if err := tx.QueryRow(r.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		r.t.Fatal(err)
	}
	return tx, pid
}

// deleteInFlight is a user delete that has removed the user and not committed.
func (r invitationRace) deleteInFlight() (pgx.Tx, int) {
	return r.begin(`DELETE FROM users WHERE tenant_id = 'acme' AND subject = 'alice'`)
}

func (r invitationRace) noInvitations() {
	r.t.Helper()
	if rows, err := r.s.GateInvitationList(r.ctx, "acme", true); err != nil || len(rows) != 0 {
		r.t.Fatalf("invitations of a deleted user = %+v, %v", rows, err)
	}
}

func TestGateInvitationCreate_WaitsForAUserDeleteInFlight(t *testing.T) {
	r := newInvitationRace(t)
	del, pid := r.deleteInFlight()
	done := make(chan error, 1)
	go func() { done <- r.invite() }()
	waitBlockedBy(t, r.s, pid)
	if err := del.Commit(r.ctx); err != nil {
		t.Fatal(err)
	}
	var nf *store.ErrNotFound
	if err := <-done; !errors.As(err, &nf) {
		t.Fatalf("inviting a user deleted meanwhile = %v, want not found", err)
	}
	r.noInvitations()
}

func TestGateInvitationCreate_UserDeleteBehindItRemovesTheInvitation(t *testing.T) {
	r := newInvitationRace(t)
	// Another invitation for the address, uncommitted, stops the create at
	// its insert: it holds the user by then.
	other, otherPID := r.begin(`INSERT INTO gate_invitations (id, tenant_id, gate, issuer, email_norm, subject, created_at, expires_at)
		VALUES ('giv-other', 'other', 'google', 'https://idp', 'a@example.com', 'eve', $1, $1)`, r.at)
	invited := make(chan error, 1)
	go func() { invited <- r.invite() }()
	createPID := waitBlockedBy(t, r.s, otherPID)

	deleted := make(chan error, 1)
	go func() {
		_, err := r.s.UserDelete(r.ctx, "acme", "alice")
		deleted <- err
	}()
	waitBlockedBy(t, r.s, createPID)
	if err := other.Rollback(r.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-invited; err != nil {
		t.Fatalf("invite: %v", err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("delete: %v", err)
	}
	r.noInvitations()
}

func TestGateInvitationRedeem_WaitsForAUserDeleteInFlight(t *testing.T) {
	r := newInvitationRace(t)
	if err := r.invite(); err != nil {
		t.Fatal(err)
	}
	del, pid := r.deleteInFlight()
	type result struct {
		ok  bool
		err error
	}
	done := make(chan result, 1)
	go func() {
		_, ok, err := r.s.GateInvitationRedeem(r.ctx, r.inv.ID, store.UserIdentityRow{TenantID: "acme", Subject: "alice", Gate: "google",
			Issuer: "https://idp", ExternalSubject: "g-1", CreatedAt: r.at})
		done <- result{ok, err}
	}()
	waitBlockedBy(t, r.s, pid)
	// What the rest of UserDelete does to the invitations. The redemption
	// must not hold one while it waits for the user, or the two deadlock.
	if _, err := del.Exec(r.ctx, `DELETE FROM gate_invitations WHERE tenant_id = 'acme' AND subject = 'alice'`); err != nil {
		t.Fatalf("the delete could not finish behind the redemption: %v", err)
	}
	if err := del.Commit(r.ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.err != nil || got.ok {
		t.Fatalf("redeeming for a user deleted meanwhile = %+v, want refused", got)
	}
	var nf *store.ErrNotFound
	if _, err := r.s.UserIdentityGet(r.ctx, "google", "https://idp", "g-1"); !errors.As(err, &nf) {
		t.Fatalf("the refused redemption left an identity: %v", err)
	}
}

// A sign-in that links an account while an unlink of it is in flight waits for
// the unlink and then sees it. Asking before the insert would miss it.
func TestUserIdentityCreate_WaitsForAnUnlinkInFlight(t *testing.T) {
	r := newInvitationRace(t)
	id := store.UserIdentityRow{TenantID: "acme", Subject: "alice", Gate: "google", Issuer: "https://idp", ExternalSubject: "g-1", CreatedAt: r.at}
	if err := r.s.UserIdentityCreate(r.ctx, id); err != nil {
		t.Fatal(err)
	}
	unlink, pid := r.begin(`DELETE FROM user_identities WHERE tenant_id = 'acme' AND subject = 'alice'`)
	if _, err := unlink.Exec(r.ctx, `INSERT INTO user_identity_unlinks (tenant_id, gate, issuer, external_subject, subject, unlinked_at, by_operator)
		VALUES ('acme', 'google', 'https://idp', 'g-1', 'alice', $1, TRUE)`, r.at); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- r.s.UserIdentityCreate(r.ctx, id) }()
	waitBlockedBy(t, r.s, pid)
	if err := unlink.Commit(r.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, store.ErrIdentityUnlinked) {
		t.Fatalf("linking an account unlinked meanwhile = %v, want ErrIdentityUnlinked", err)
	}
	var nf *store.ErrNotFound
	if _, err := r.s.UserIdentityGet(r.ctx, "google", "https://idp", "g-1"); !errors.As(err, &nf) {
		t.Fatalf("the refused insert left an identity: %v", err)
	}
}
