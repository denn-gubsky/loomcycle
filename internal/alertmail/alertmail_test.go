package alertmail

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// fakeServer is a mail server that keeps what it was sent.
type fakeServer struct {
	t        *testing.T
	ln       net.Listener
	conf     *tls.Config
	roots    *x509.CertPool
	implicit bool
	noTLS    bool   // does not offer STARTTLS
	authSays string // the answer to AUTH, "235 ok" when empty
	refuse   string // a recipient it does not take
	silent   bool   // never answers
	mute     bool   // takes the message and says nothing

	mu    sync.Mutex
	lines []string // commands and data, "TLS " before those that came encrypted
}

func startServer(t *testing.T, f *fakeServer) (*fakeServer, Server) {
	t.Helper()
	https := httptest.NewTLSServer(nil)
	t.Cleanup(https.Close)
	f.t, f.conf, f.roots = t, &tls.Config{Certificates: https.TLS.Certificates}, x509.NewCertPool()
	f.roots.AddCert(https.Certificate())
	var err error
	if f.ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.ln.Close() })
	go func() {
		for {
			c, err := f.ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f, Server{Host: "127.0.0.1", Port: f.ln.Addr().(*net.TCPAddr).Port, TLS: TLSStart, From: "loom@example.com",
		To: []string{"ops@example.com", "sec@example.com"}, RootCAs: f.roots}
}

func (f *fakeServer) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	if f.silent {
		_, _ = c.Read(make([]byte, 1))
		return
	}
	mark := ""
	if f.implicit {
		c, mark = tls.Server(c, f.conf), "TLS "
	}
	r := bufio.NewReader(c)
	say := func(s string) { _, _ = fmt.Fprintf(c, "%s\r\n", s) }
	say("220 fake")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSpace(line)
		f.mu.Lock()
		f.lines = append(f.lines, mark+line)
		f.mu.Unlock()
		switch verb, _, _ := strings.Cut(line, " "); verb {
		case "EHLO":
			if !f.noTLS && mark == "" {
				say("250-fake\r\n250-STARTTLS\r\n250 AUTH PLAIN")
			} else {
				say("250-fake\r\n250 AUTH PLAIN")
			}
		case "STARTTLS":
			say("220 go")
			c, mark = tls.Server(c, f.conf), "TLS "
			r = bufio.NewReader(c)
		case "AUTH":
			if f.authSays != "" {
				say(f.authSays)
			} else {
				say("235 ok")
			}
		case "RCPT":
			if f.refuse != "" && strings.Contains(line, f.refuse) {
				say("550 no such")
				continue
			}
			say("250 ok")
		case "DATA":
			say("354 go")
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l = strings.TrimRight(l, "\r\n"); l == "." {
					break
				}
				f.mu.Lock()
				f.lines = append(f.lines, l)
				f.mu.Unlock()
			}
			if f.mute {
				return
			}
			say("250 kept")
		case "QUIT":
			return // without a goodbye
		default:
			say("250 ok")
		}
	}
}

func (f *fakeServer) got() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.lines, "\n")
}

var noon = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

func TestSend_SignsInAndSendsOnlyOverTLS(t *testing.T) {
	for _, implicit := range []bool{false, true} {
		f, s := startServer(t, &fakeServer{implicit: implicit})
		if implicit {
			s.TLS = TLSImplicit
		}
		s.Username, s.Password = "loom", "hunter2"
		if refused, err := Send(context.Background(), s, Message{ID: "id1", Subject: "Attack ✱ started", Body: "first\n.\nlast\n", Date: noon}); refused != 0 || err != nil {
			t.Fatalf("implicit %v: %d refused, %v", implicit, refused, err)
		}
		got := f.got()
		cred := base64.StdEncoding.EncodeToString([]byte("\x00loom\x00hunter2"))
		for _, want := range []string{"TLS AUTH PLAIN " + cred, "TLS MAIL FROM:<loom@example.com>", "TLS RCPT TO:<ops@example.com>",
			"TLS RCPT TO:<sec@example.com>", "Subject: =?utf-8?q?Attack_=E2=9C=B1_started?=", "Message-ID: <id1@example.com>", "Date: Sat, 26 Dec 2026 12:00:00 +0000", "first\n..\nlast"} {
			if !strings.Contains(got, want) {
				t.Errorf("implicit %v: no %q in:\n%s", implicit, want, got)
			}
		}
	}
}

func TestSend_NeverFallsBackToPlainText(t *testing.T) {
	f, s := startServer(t, &fakeServer{noTLS: true})
	s.Username, s.Password = "loom", "hunter2"
	if _, err := Send(context.Background(), s, Message{ID: "id1", Subject: "x", Body: "y", Date: noon}); err == nil || !strings.Contains(err.Error(), "does not offer it") {
		t.Fatalf("err = %v", err)
	}
	if got := f.got(); strings.Contains(got, "AUTH") || strings.Contains(got, "MAIL") {
		t.Fatalf("sent in plain text:\n%s", got)
	}
	_, s = startServer(t, &fakeServer{})
	s.RootCAs = x509.NewCertPool()
	if _, err := Send(context.Background(), s, Message{ID: "id1", Subject: "x", Body: "y", Date: noon}); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("an unknown certificate: %v", err)
	}
}

func TestSend_PlainTextToThisMachine(t *testing.T) {
	f, s := startServer(t, &fakeServer{noTLS: true})
	s.TLS = TLSNone
	if _, err := Send(context.Background(), s, Message{ID: "id1", Subject: "x", Body: "y", Date: noon}); err != nil || !strings.Contains(f.got(), "Subject: x") {
		t.Fatalf("%v\n%s", err, f.got())
	}
}

func TestSend_OneRefusedRecipientDoesNotStopTheOthers(t *testing.T) {
	f, s := startServer(t, &fakeServer{refuse: "ops@"})
	if refused, err := Send(context.Background(), s, Message{ID: "id1", Subject: "x", Body: "y", Date: noon}); refused != 1 || err != nil || !strings.Contains(f.got(), "Subject: x") {
		t.Fatalf("%d refused, %v", refused, err)
	}
	_, s = startServer(t, &fakeServer{refuse: "@example.com"})
	if refused, err := Send(context.Background(), s, Message{ID: "id1", Subject: "x", Body: "y", Date: noon}); refused != 2 || err == nil {
		t.Fatalf("nobody took it: %d refused, %v", refused, err)
	}
}

func TestSend_AnErrorNeverHoldsThePassword(t *testing.T) {
	_, s := startServer(t, &fakeServer{authSays: "535 bad password hunter2"})
	s.Username, s.Password = "loom", "hunter2"
	_, err := Send(context.Background(), s, Message{ID: "id1", Subject: "x", Body: "y", Date: noon})
	if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "535") {
		t.Fatalf("err = %v", err)
	}
	_, s = startServer(t, &fakeServer{authSays: "hunter2 is wrong"}) // not an SMTP answer
	s.Username, s.Password = "loom", "hunter2"
	if _, err = Send(context.Background(), s, Message{}); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v", err)
	}
	f, s := startServer(t, &fakeServer{})
	s.Username = "loom"
	if _, err = Send(context.Background(), s, Message{}); err == nil || !strings.Contains(err.Error(), "not set") || strings.Contains(f.got(), "MAIL") {
		t.Fatalf("no password: %v", err)
	}
}

func TestSend_AMessageTheServerDoesNotConfirm(t *testing.T) {
	_, s := startServer(t, &fakeServer{mute: true})
	if _, err := Send(context.Background(), s, Message{ID: "id1", Date: noon}); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("err = %v", err)
	}
}

func TestOneLine_IsShortValidText(t *testing.T) {
	if got := oneLine("550 ung\xfcltig\r\nzwei\x00" + strings.Repeat("x", 400)); !utf8.ValidString(got) || strings.ContainsAny(got, "\r\n\x00") || len(got) > 310 || !strings.HasPrefix(got, "550 ung?ltig zwei ") {
		t.Fatalf("%q", got)
	}
}

func TestSend_RefusesALineBreakInAHeader(t *testing.T) {
	for _, s := range []Server{{From: "a@b.c\r\nBcc: x@y.z", To: []string{"o@b.c"}}, {From: "a@b.c", To: []string{"o@b.c\nX: y"}}} {
		if _, err := message(s, Message{Subject: "x"}); err == nil {
			t.Errorf("%+v was accepted", s)
		}
	}
	if m, err := message(Server{From: "a@b.c", To: []string{"o@b.c"}}, Message{Subject: "x\r\nBcc: z@y.x"}); err == nil && strings.Contains(string(m), "\nBcc") {
		t.Errorf("the subject made a header:\n%s", m)
	}
}

func TestSend_GivesUpOnASilentServer(t *testing.T) {
	_, s := startServer(t, &fakeServer{silent: true})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := Send(ctx, s, Message{ID: "id1", Subject: "x", Body: "y", Date: noon}); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("no error")
		}
	case <-time.After(Timeout):
		t.Fatal("still waiting")
	}
}

func TestAddress(t *testing.T) {
	for in, want := range map[string]string{"a@b.c": "a@b.c", " Ops <a@b.c> ": "a@b.c", "": "", "ops": "", "a@b.c, d@e.f": "", "a@b.c\r\nX: y": "", "ä@b.c": "", `"a,b"@c.d`: "", `"a>b"@c.d`: ""} {
		if got, err := Address(in); got != want || (err == nil) != (want != "") {
			t.Errorf("Address(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}
