// Package bodydeadline bounds how long the request body of a caller who has
// shown no credential yet may take to arrive, and what is left of anybody's
// once it is refused.
//
// The server sets no ReadTimeout (event streams and long run requests share
// it), so without this a sender that declares a body and stalls holds a
// goroutine and a connection for as long as it likes. That is so even when the
// handler never reads the body: net/http reads what is left of it before it
// sends the answer.
//
// The deadline ends with the body: net/http takes it off when it reaches the
// body's end and starts to watch the connection for a client that goes away.
// So a request may be served for longer than the timeout, provided its body was
// read to the end. A JSON decoder may stop before that, at the end of the
// value; net/http then reads the rest at the first write, and when the deadline
// has passed by then the request's context ends. That is harmless to a handler
// that answers once. One that goes on after its first write uses Buffer.
//
// A gate that learns who the caller is before the body is read calls Set first
// and Clear once it lets the caller through: every refusal is then bounded, and
// a caller it admits sends its body as slowly as it needs to.
package bodydeadline

import (
	"bytes"
	"io"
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

// Clear takes off the deadline Set put on r. Call it before the body is read.
func Clear(w http.ResponseWriter, r *http.Request) {
	if r.Body == nil || r.Body == http.NoBody {
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
}

// Buffer is Set for a handler that streams its answer: it reads r's body to the
// end, at most limit bytes of it, before the handler runs. A body that is too
// large, or does not arrive in time, gives the handler what did arrive and then
// the error.
func Buffer(w http.ResponseWriter, r *http.Request, limit int64, timeout time.Duration) {
	if r.Body == nil || r.Body == http.NoBody {
		return
	}
	Set(w, r, timeout)
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var body io.Reader = bytes.NewReader(b)
	if err != nil {
		body = io.MultiReader(body, failing{err})
	}
	r.Body = io.NopCloser(body)
}

type failing struct{ err error }

func (f failing) Read([]byte) (int, error) { return 0, f.err }
