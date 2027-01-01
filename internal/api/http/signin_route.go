package http

import (
	"net/http"
	"net/url"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/api/bodydeadline"
)

// signIn serves a route that takes a credential from someone not signed in yet
// (a password, a code, a link, an assertion, a one-time state). Each keeps its
// own limits; what they share is here: a refusal takes at least
// authguard.MinRefusal from the start of the request, whatever it was refused
// for, so its time does not say why (RFC JB §5). An accepted sign-in is never
// held. The body has a deadline, as every anonymousPost's. TestSignInRoutes_EveryPublicRouteIsPlaced lists the routes that are
// and are not served through it.
func (s *Server) signIn(next http.HandlerFunc) http.Handler {
	return s.anonymousPost(func(w http.ResponseWriter, r *http.Request) {
		next(&refusalWriter{ResponseWriter: w, hold: func(began time.Time) { s.AuthGuard().Hold(r.Context(), began) }, began: time.Now()}, r)
	})
}

// bodyDeadline gives the body of every request to next a deadline. net/http
// reads what is left of a body before it sends an answer, so on any route, an
// unknown path included, a sender that declares a body and stalls would hold
// its connection (the server has no ReadTimeout).
//
// authMiddleware takes the deadline off a caller it admits, who may upload for
// longer. It is set again when the handler returns: what is left then is a body
// the handler did not want, as when it refused the request unread.
func (s *Server) bodyDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodydeadline.Set(w, r, s.bodyReadTimeout)
		next.ServeHTTP(w, r)
		bodydeadline.Set(w, r, s.bodyReadTimeout)
	})
}

// anonymousPost serves a POST anyone may send: its body has a deadline, so a
// sender that stalls does not hold a goroutine and a connection
// (bodydeadline). A handler that never reads the body needs it too.
func (s *Server) anonymousPost(next http.HandlerFunc) http.Handler {
	return recoveryMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodydeadline.Set(w, r, s.bodyReadTimeout)
		next(w, r)
	}))
}

// refusalWriter holds a refusal's first byte back until it may be sent.
// http.MaxBytesReader does not see the server's writer through it, so a body
// over the limit is refused without the connection being marked to close.
// It has no Write of its own: a body sent without a status is a 200, never held.
type refusalWriter struct {
	http.ResponseWriter
	hold  func(began time.Time)
	began time.Time
	wrote bool
}

func (w *refusalWriter) WriteHeader(status int) {
	if !w.wrote && status >= 200 {
		w.wrote = true
		if refusal(status, w.Header()) {
			w.hold(w.began)
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

// Unwrap gives http.ResponseController the server's own writer.
func (w *refusalWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// refusal reports whether an answer refuses the request: a client error, or
// the redirect that carries one back to the login page or to an app.
func refusal(status int, h http.Header) bool {
	if status >= 400 && status < 500 {
		return true
	}
	if status < 300 || status >= 400 {
		return false
	}
	u, err := url.Parse(h.Get("Location"))
	return err == nil && u.Query().Has("error")
}
