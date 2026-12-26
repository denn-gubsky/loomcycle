package http

// oauth_fresh.go — an app that asks for a new sign-in (RFC JC, L10): GET
// /v1/_oauth/authorize?…&prompt=login or prompt=select_account.
//
// A person who signs out of an app and then signs in again expects to be asked
// who they are. Their loomcycle session usually still stands, so authorize
// used to answer at once with a code for the same person.
//
// With either value a session counts only when it was created after the app
// asked. authorize marks that moment: a row in the login-state table (10
// minutes, used once) holding a hash of the request, and its key in an
// HttpOnly, SameSite=Strict cookie. The browser comes back with the same query
// once the person has signed in, and a code is issued if their session is newer
// than the mark. The mark names no person and grants nothing.
//
// The request ends no session, so a link on another site cannot sign anybody
// out; signing in replaces the browser's session as it always does. What the
// person is asked depends on the gate: a provider is passed the prompt as far
// as it documents one, and may still sign them in without a question.
//
// A gate hint needs no mark: the hinted gate's login starts at once, whatever
// session the browser has, and its callback issues the code for the session it
// just made (oauth_gate_hint.go).

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authgate"
	"github.com/denn-gubsky/loomcycle/internal/authgate/codeflow"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

const (
	freshCookieSecure = "__Host-lc_fresh"
	freshCookiePlain  = "lc_fresh"
	// freshGate fills the row's required gate. No gate can have this name, so
	// a provider's callback can never use the row as a login.
	freshGate = "(authorize)"
)

// freshPrompt reads an authorize request's prompt: "login" or
// "select_account" when it asks for a new sign-in, "" for no prompt and for
// one this server does not take (an OIDC client is refused that,
// oidcRefusedAuthorize; a plain client's is ignored, as it always was). prompt
// is a space-separated list; login is the stricter of the two and wins.
func freshPrompt(v string) string {
	out := ""
	for _, p := range strings.Fields(v) {
		switch p {
		case authgate.PromptLogin:
			out = authgate.PromptLogin
		case authgate.PromptSelectAccount:
			if out == "" {
				out = authgate.PromptSelectAccount
			}
		default:
			return ""
		}
	}
	return out
}

// returnToPrompt is the prompt of the app request a gate's login returns to
// through the login page (/ui/login?oauth=<the authorize query>), "" for any
// other destination.
func returnToPrompt(returnTo string) string {
	u, err := url.Parse(returnTo)
	if err != nil || u.Path != "/ui/login" {
		return ""
	}
	q, err := url.ParseQuery(u.Query().Get("oauth"))
	if err != nil {
		return ""
	}
	return freshPrompt(q.Get("prompt"))
}

// freshRequestHash identifies an authorize request by its parameters, in one
// order and encoding: the query comes back through the browser's own URL
// handling, which may spell it differently.
func freshRequestHash(q map[string]string) string {
	v := make(url.Values, len(q))
	for k, s := range q {
		v.Set(k, s)
	}
	sum := sha256.Sum256([]byte("loomcycle-authorize\x00" + v.Encode()))
	return hex.EncodeToString(sum[:])
}

func (s *Server) freshCookieName(r *http.Request) string {
	if s.requestSecure(r) {
		return freshCookieSecure
	}
	return freshCookiePlain
}

// freshMark is the live mark this browser holds for the request q. ok is false
// when there is none.
func (s *Server) freshMark(r *http.Request, q map[string]string) (row store.AuthLoginStateRow, ok bool, err error) {
	c, err := r.Cookie(s.freshCookieName(r))
	if err != nil || c.Value == "" || len(c.Value) > 256 {
		return row, false, nil
	}
	row, err = s.store.AuthLoginStateGet(r.Context(), codeflow.StateHash(c.Value), time.Now())
	if isNotFound(err) {
		return row, false, nil
	}
	if err != nil {
		return row, false, err
	}
	return row, row.Purpose == store.LoginPurposeFresh && row.ReturnTo == freshRequestHash(q), nil
}

// sessionAnswersFreshRequest reports whether sess was made after the app asked
// for the new sign-in in q, and uses up the mark when it was. A browser that
// holds no mark for the request gets one: this is the moment the app asked.
func (s *Server) sessionAnswersFreshRequest(w http.ResponseWriter, r *http.Request, q map[string]string, sess *store.UISessionRow) (bool, error) {
	mark, ok, err := s.freshMark(r, q)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, s.markFreshRequest(w, r, q)
	}
	if sess == nil || !sess.CreatedAt.After(mark.CreatedAt) {
		return false, nil
	}
	if _, err := s.store.AuthLoginStateConsume(r.Context(), mark.StateHash, time.Now()); err != nil {
		if isNotFound(err) { // another tab used it just now
			return false, s.markFreshRequest(w, r, q)
		}
		return false, err
	}
	c := s.transportCookie(r, s.freshCookieName(r), "", -1)
	c.Secure = true
	http.SetCookie(w, c)
	return true, nil
}

// markFreshRequest records that the app asked for a new sign-in now.
func (s *Server) markFreshRequest(w http.ResponseWriter, r *http.Request, q map[string]string) error {
	l, err := codeflow.NewLogin()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if err := s.store.AuthLoginStateCreate(r.Context(), store.AuthLoginStateRow{StateHash: codeflow.StateHash(l.State),
		Gate: freshGate, BindingHash: codeflow.BindingHash(l.Secret), Purpose: store.LoginPurposeFresh,
		ReturnTo: freshRequestHash(q), CreatedAt: now, ExpiresAt: now.Add(codeflow.TTL)}); err != nil {
		return err
	}
	c := s.transportCookie(r, s.freshCookieName(r), l.State, int(codeflow.TTL/time.Second))
	c.Secure = true
	http.SetCookie(w, c)
	return nil
}

// appNeedsNewSignIn is the login page's question: does the app sign-in it
// serves (?oauth=) ask for a new sign-in that this browser has not made? The
// page then waits for one instead of continuing with the session it has.
// authorize decides again; a read that fails here reads as "yes".
func (s *Server) appNeedsNewSignIn(r *http.Request) bool {
	v, err := url.ParseQuery(r.URL.Query().Get("oauth"))
	if err != nil {
		return false
	}
	q, ok := singleParams(v)
	if !ok || freshPrompt(q["prompt"]) == "" {
		return false
	}
	if s.store == nil {
		return true
	}
	mark, ok, err := s.freshMark(r, q)
	if err != nil || !ok {
		return true
	}
	id, ok := s.sessionIDFromCookie(r)
	if !ok {
		return true
	}
	_, ui, ok := s.sessionPrincipal(r, id)
	return !ok || ui.session == nil || !ui.session.CreatedAt.After(mark.CreatedAt)
}
