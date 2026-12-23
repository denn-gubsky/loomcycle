package streamhttp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Vendors answer over HTTP/2 where the client offers it. http.Transport.Clone
// copies the offer and not the ability, so a plain copy cannot read the answer.
func TestWithoutHeaderTimeout_StillReadsAnHTTP2Answer(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, r.Proto+" "+string(body))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	for name, usedBefore := range map[string]bool{"copied before a call": false, "copied after a call": true} {
		t.Run(name, func(t *testing.T) {
			c := NewClient(time.Minute)
			tr := c.Transport.(*http.Transport)
			// Makes net/http set up HTTP/2 as it does before a first call. A TLS
			// config given earlier would turn HTTP/2 off, and hide the fault.
			tr.CloseIdleConnections()
			tr.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
			if usedBefore {
				if got := post(t, c, srv.URL); got != "HTTP/2.0 hello" {
					t.Fatalf("the client itself got %q", got)
				}
			}
			if got := post(t, WithoutHeaderTimeout(c), srv.URL); got != "HTTP/2.0 hello" {
				t.Fatalf("got %q, want the answer over HTTP/2", got)
			}
		})
	}
}

func post(t *testing.T, c *http.Client, url string) string {
	t.Helper()
	resp, err := c.Post(url, "text/plain", strings.NewReader("hello"))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
