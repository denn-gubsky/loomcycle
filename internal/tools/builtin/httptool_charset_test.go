package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// cp1251 encodes s as windows-1251, the way a Russian-language site serves it.
func cp1251(t *testing.T, s string) string {
	t.Helper()
	out, err := charmap.Windows1251.NewEncoder().String(s)
	if err != nil {
		t.Fatalf("encode windows-1251: %v", err)
	}
	return out
}

// serveBody answers every request with body under contentType and status.
func serveBody(t *testing.T, status int, contentType, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func runHTTP(t *testing.T, h *HTTP, args map[string]any) tools.Result {
	t.Helper()
	in, _ := json.Marshal(args)
	res, err := h.Execute(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func runWebFetch(t *testing.T, f *WebFetch, args map[string]any) tools.Result {
	t.Helper()
	in, _ := json.Marshal(args)
	res, err := f.Execute(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

const cyrillic = "Новости дня: Привет, мир"

// An HTML page that declares windows-1251 only in a <meta charset> reads as
// Cyrillic, from both tools, and HTTP says what it decoded from (RFC HO D2).
func TestHTTP_Windows1251HTMLByMetaCharsetReadsAsCyrillic(t *testing.T) {
	page := `<html><head><meta charset="windows-1251"><title>x</title></head><body><p>` + cp1251(t, cyrillic) + `</p></body></html>`
	srv := serveBody(t, 200, "text/html", page)
	h := &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true}

	res := runHTTP(t, h, map[string]any{"method": "GET", "url": srv.URL})
	if res.IsError || !strings.Contains(res.Text, cyrillic) {
		t.Fatalf("HTTP result lacks the Cyrillic text: %q", res.Text)
	}
	if !strings.Contains(res.Text, "X-Loomcycle-Decoded-From: windows-1251\n") {
		t.Errorf("HTTP result lacks the decoded-from head line: %q", res.Text)
	}

	wf := runWebFetch(t, &WebFetch{HTTP: h}, map[string]any{"url": srv.URL})
	if wf.IsError || !strings.Contains(wf.Text, cyrillic) {
		t.Errorf("WebFetch result lacks the Cyrillic text: %q", wf.Text)
	}
}

// The http-equiv form of the declaration counts too.
func TestHTTP_Windows1251HTMLByHTTPEquivReadsAsCyrillic(t *testing.T) {
	page := `<html><head><meta http-equiv="Content-Type" content="text/html; charset=windows-1251"></head><body>` + cp1251(t, cyrillic) + `</body></html>`
	srv := serveBody(t, 200, "text/html", page)
	h := &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true}
	if res := runHTTP(t, h, map[string]any{"method": "GET", "url": srv.URL}); !strings.Contains(res.Text, cyrillic) {
		t.Fatalf("HTTP result lacks the Cyrillic text: %q", res.Text)
	}
}

// A feed that declares windows-1251 only in its XML prolog reads as Cyrillic.
func TestHTTP_Windows1251XMLFeedByPrologReadsAsCyrillic(t *testing.T) {
	feed := `<?xml version="1.0" encoding="windows-1251"?>` + "\n<rss><channel><item><title>" + cp1251(t, cyrillic) + "</title></item></channel></rss>"
	srv := serveBody(t, 200, "application/rss+xml", feed)
	h := &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true}
	res := runHTTP(t, h, map[string]any{"method": "GET", "url": srv.URL})
	if res.IsError || !strings.Contains(res.Text, "<title>"+cyrillic+"</title>") {
		t.Fatalf("HTTP result lacks the Cyrillic title: %q", res.Text)
	}
	if !strings.Contains(res.Text, "X-Loomcycle-Decoded-From: windows-1251\n") {
		t.Errorf("HTTP result lacks the decoded-from head line: %q", res.Text)
	}
}

// The Content-Type charset is the first source, ahead of the body's own.
func TestHTTP_ContentTypeCharsetWinsOverMeta(t *testing.T) {
	body, err := charmap.KOI8R.NewEncoder().String(cyrillic)
	if err != nil {
		t.Fatal(err)
	}
	page := `<html><head><meta charset="windows-1251"></head><body>` + body + `</body></html>`
	srv := serveBody(t, 200, "text/html; charset=koi8-r", page)
	h := &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true}
	res := runHTTP(t, h, map[string]any{"method": "GET", "url": srv.URL})
	if !strings.Contains(res.Text, cyrillic) || !strings.Contains(res.Text, "X-Loomcycle-Decoded-From: koi8-r\n") {
		t.Fatalf("want koi8-r decoding: %q", res.Text)
	}
}

// A UTF-8 body, declared or not, is returned as it was, with no head line.
func TestHTTP_UTF8BodyIsUnchangedAndCarriesNoDecodedLine(t *testing.T) {
	for _, ct := range []string{"text/html; charset=utf-8", "text/html", "application/json"} {
		srv := serveBody(t, 200, ct, `{"t":"`+cyrillic+`"}`)
		h := &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true}
		res := runHTTP(t, h, map[string]any{"method": "GET", "url": srv.URL})
		if !strings.HasSuffix(res.Text, "\n\n"+`{"t":"`+cyrillic+`"}`) || strings.Contains(res.Text, "X-Loomcycle-Decoded-From") {
			t.Errorf("%s: body changed or head line added: %q", ct, res.Text)
		}
	}
}

// The cap counts decoded bytes and never splits a multi-byte rune.
func TestHTTP_DecodedBodyCutOnARuneBoundary(t *testing.T) {
	srv := serveBody(t, 200, "text/plain; charset=windows-1251", cp1251(t, strings.Repeat("Ж", 500)))
	h := &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true, MaxResponseBytes: 101}
	res := runHTTP(t, h, map[string]any{"method": "GET", "url": srv.URL})
	if !utf8.ValidString(res.Text) {
		t.Fatalf("result is not valid UTF-8: %q", res.Text)
	}
	body := res.Text[strings.Index(res.Text, "\n\n")+2:]
	if want := strings.Repeat("Ж", 50) + "\n[truncated at 101 bytes]"; body != want {
		t.Errorf("body = %q, want %q", body, want)
	}
}

// A non-2xx WebFetch result names the status before the text, so a 403
// bot-protection page does not read as the article (RFC HO D3).
func TestWebFetch_Non2xxResultStartsWithStatusLine(t *testing.T) {
	srv := serveBody(t, 403, "text/html", "<html><body><h1>Access denied</h1></body></html>")
	f := &WebFetch{HTTP: &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true}}
	res := runWebFetch(t, f, map[string]any{"url": srv.URL})
	if res.IsError {
		t.Fatalf("without fail_on_status a 403 is not an error: %q", res.Text)
	}
	if want := "[status 403]\nAccess denied"; res.Text != want {
		t.Errorf("text = %q, want %q", res.Text, want)
	}
}

// A 2xx WebFetch result carries no status line.
func TestWebFetch_2xxResultHasNoStatusLine(t *testing.T) {
	srv := serveBody(t, 200, "text/html", "<html><body><h1>Article</h1></body></html>")
	f := &WebFetch{HTTP: &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true}}
	if res := runWebFetch(t, f, map[string]any{"url": srv.URL, "fail_on_status": true}); res.IsError || res.Text != "Article" {
		t.Errorf("result = %+v, want plain Article", res)
	}
}

// fail_on_status turns a 4xx or 5xx into an error naming the status and host.
func TestWebFetch_FailOnStatusReturnsErrorOn4xxAnd5xx(t *testing.T) {
	for _, status := range []int{403, 503} {
		srv := serveBody(t, status, "text/html", "<p>nope</p>")
		host := mustHost(t, srv.URL)
		f := &WebFetch{HTTP: &HTTP{HostAllowlist: []string{host}, AllowPrivateIPs: true}}
		res := runWebFetch(t, f, map[string]any{"url": srv.URL, "fail_on_status": true})
		if want := fmt.Sprintf("status %d from %s", status, host); !res.IsError || res.Text != want {
			t.Errorf("result = %+v, want IsError %q", res, want)
		}
	}
}

// Under a raised operator ceiling, max_bytes returns a body above 256 KiB
// whole, with no marker (RFC HO D1).
func TestHTTP_MaxBytesUnderRaisedCeilingReturnsWholeBody(t *testing.T) {
	big := strings.Repeat("x", 600<<10)
	srv := serveBody(t, 200, "application/xml", big)
	h := &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true, MaxResponseCeiling: 8 << 20}
	res := runHTTP(t, h, map[string]any{"method": "GET", "url": srv.URL, "max_bytes": 1 << 20})
	if res.IsError || !strings.HasSuffix(res.Text, "\n\n"+big) {
		t.Fatalf("body not returned whole; tail = %q", res.Text[max(0, len(res.Text)-80):])
	}
}

// Without max_bytes a raised ceiling changes nothing: the call still stops at
// 256 KiB, with today's marker.
func TestHTTP_NoMaxBytesKeeps256KiBUnderRaisedCeiling(t *testing.T) {
	srv := serveBody(t, 200, "text/plain", strings.Repeat("x", 300<<10))
	h := &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true, MaxResponseCeiling: 8 << 20}
	res := runHTTP(t, h, map[string]any{"method": "GET", "url": srv.URL})
	if !strings.HasSuffix(res.Text, strings.Repeat("x", 1024)+"\n[truncated at 262144 bytes]") {
		t.Errorf("default cap moved; tail = %q", res.Text[len(res.Text)-80:])
	}
}

// max_bytes above the ceiling is clamped, not refused, and the marker says the
// ceiling cut it.
func TestHTTP_MaxBytesAboveCeilingIsClampedAndSaysCeiling(t *testing.T) {
	srv := serveBody(t, 200, "text/plain", strings.Repeat("x", 600<<10))
	h := &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true, MaxResponseCeiling: 512 << 10}
	res := runHTTP(t, h, map[string]any{"method": "GET", "url": srv.URL, "max_bytes": 4 << 20})
	if res.IsError || !strings.HasSuffix(res.Text, "\n[truncated at 524288 bytes; ceiling]") {
		t.Errorf("want a clamp at the ceiling; tail = %q", res.Text[len(res.Text)-80:])
	}
}

// A non-positive max_bytes is refused rather than read as "no cap".
func TestHTTP_NonPositiveMaxBytesIsRefused(t *testing.T) {
	srv := serveBody(t, 200, "text/plain", "body")
	h := &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true}
	if res := runHTTP(t, h, map[string]any{"method": "GET", "url": srv.URL, "max_bytes": 0}); !res.IsError {
		t.Errorf("max_bytes 0 accepted: %q", res.Text)
	}
}

// WebFetch's raw read stays at 2 MiB by default when an operator ceiling is
// set below it, and max_raw_bytes may go up to max(ceiling, 2 MiB).
func TestWebFetch_MaxRawBytesClampedToTwoMiBFloorOfCeiling(t *testing.T) {
	page := "<p>" + strings.Repeat("y", 3<<20) + "</p>"
	srv := serveBody(t, 200, "text/html", page)
	f := &WebFetch{HTTP: &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true, MaxResponseCeiling: 256 << 10}, MaxOutputBytes: 8 << 20}

	res := runWebFetch(t, f, map[string]any{"url": srv.URL, "max_chars": 8 << 20})
	if got := strings.Count(res.Text, "y"); got != (2<<20)-3 || !strings.HasSuffix(res.Text, "\n[truncated]") {
		t.Errorf("default raw read: %d y's, tail %q; want 2 MiB less the tag and [truncated]", got, res.Text[len(res.Text)-40:])
	}
	res = runWebFetch(t, f, map[string]any{"url": srv.URL, "max_chars": 8 << 20, "max_raw_bytes": 64 << 20})
	const marker = "\n[truncated at 2097152 bytes; ceiling]"
	if got := strings.Count(strings.TrimSuffix(res.Text, marker), "y"); got != (2<<20)-3 || !strings.HasSuffix(res.Text, marker) {
		t.Errorf("clamped raw read: %d y's, tail %q", got, res.Text[len(res.Text)-60:])
	}
}

// A raised ceiling lets max_raw_bytes read a page past 2 MiB whole.
func TestWebFetch_MaxRawBytesUnderRaisedCeilingReadsWholePage(t *testing.T) {
	page := "<p>" + strings.Repeat("y", 3<<20) + "</p>"
	srv := serveBody(t, 200, "text/html", page)
	f := &WebFetch{HTTP: &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true, MaxResponseCeiling: 8 << 20}, MaxOutputBytes: 8 << 20}
	res := runWebFetch(t, f, map[string]any{"url": srv.URL, "max_chars": 8 << 20, "max_raw_bytes": 4 << 20})
	if res.Text != strings.Repeat("y", 3<<20) {
		t.Errorf("page not read whole: len %d, tail %q", len(res.Text), res.Text[max(0, len(res.Text)-40):])
	}
}
