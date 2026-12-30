// Package bodydeadline bounds how long the request body of a caller who has
// shown no credential yet may take to arrive.
//
// The server sets no ReadTimeout (event streams and long run requests share
// it), so without this a sender that declares a body and stalls holds a
// goroutine and a connection for as long as it likes. That is so even when the
// handler never reads the body: net/http reads what is left of it before it
// sends the answer.
//
// The deadline ends with the body: net/http takes it off when it reaches the
// body's end and starts to watch the connection for a client that goes away.
// So a request may be served for longer than the timeout.
package bodydeadline

import (
	"net/http"
	"time"
)

// Default is how long a body may take to arrive. It is generous for the
// senders these routes have: the largest body, a webhook delivery at the
// default request limit (16 MiB), arrives in well under 30 s on any link such
// a sender uses, and the others are at most about a megabyte.
const Default = 30 * time.Second

// Set gives r's body timeout (Default when zero or less) to arrive, from now.
// Call it before the body is read.
func Set(w http.ResponseWriter, r *http.Request, timeout time.Duration) {
	// With no body net/http is watching the connection already, and a
	// deadline would end the request's context while it is served.
	if r.Body == nil || r.Body == http.NoBody {
		return
	}
	if timeout <= 0 {
		timeout = Default
	}
	// A transport that cannot set one (a test recorder) reports
	// ErrNotSupported; there is no connection to hold then.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(timeout))
}
