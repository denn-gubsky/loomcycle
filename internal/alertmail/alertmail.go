// Package alertmail sends the operator a short plain-text email over SMTP. It
// is for alarms: a few messages an hour to a fixed list from the config.
package alertmail

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// How the connection to the mail server is protected.
const (
	// TLSStart begins in plain text and must upgrade before anything is sent.
	TLSStart = "starttls"
	// TLSImplicit is TLS from the first byte (port 465).
	TLSImplicit = "implicit"
	// TLSNone sends in plain text, and only to a server on this machine.
	TLSNone = "none"
)

// Timeout bounds one Send.
const Timeout = 10 * time.Second

// Server is the mail server and the fixed envelope.
type Server struct {
	Host string
	Port int
	TLS  string
	// Username is "" for a server that wants no sign-in.
	Username, Password string
	// From and To are bare addresses.
	From string
	To   []string
	// RootCAs is the system's when nil.
	RootCAs *x509.CertPool
}

// Message is one email. ID names it: a second try with the same ID is the same
// email to a receiver that drops copies.
type Message struct {
	ID, Subject, Body string
	Date              time.Time
}

// ErrUnconfirmed is a message the server was given whole and did not answer
// for. It may have arrived, so sending it again may make a copy.
var ErrUnconfirmed = errors.New("the mail server did not confirm the message; it may have arrived")

// Send delivers one message. It returns how many recipients the server
// refused; an error means that nobody got it. An error never holds the
// password, and is one short line.
func Send(ctx context.Context, s Server, m Message) (refused int, err error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	refused, err = send(ctx, s, m)
	if errors.Is(err, ErrUnconfirmed) {
		return refused, ErrUnconfirmed
	}
	if err != nil {
		return refused, errors.New(oneLine(err.Error()))
	}
	return refused, nil
}

func send(ctx context.Context, s Server, m Message) (int, error) {
	msg, err := message(s, m)
	if err != nil {
		return 0, err
	}
	conn, err := new(net.Dialer).DialContext(ctx, "tcp", net.JoinHostPort(s.Host, strconv.Itoa(s.Port)))
	if err != nil {
		return 0, fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()
	// The smtp package knows no context: closing the connection ends its reads.
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	conf := &tls.Config{ServerName: s.Host, RootCAs: s.RootCAs, MinVersion: tls.VersionTLS12}
	switch s.TLS {
	case TLSStart:
	case TLSImplicit:
		conn = tls.Client(conn, conf)
	case TLSNone:
		// The config checked the name; a name can point anywhere.
		if a, ok := conn.RemoteAddr().(*net.TCPAddr); !ok || !a.IP.IsLoopback() {
			return 0, errors.New("connect: the server is not on this machine, so it needs TLS")
		}
	default:
		return 0, fmt.Errorf("unknown tls setting %q", s.TLS)
	}
	c, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		return 0, fmt.Errorf("greeting: %w", err)
	}
	defer c.Close()
	if err := c.Hello(domainOf(s.From)); err != nil {
		return 0, fmt.Errorf("greeting: %w", err)
	}
	if s.TLS == TLSStart {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return 0, errors.New("starttls: the server does not offer it")
		}
		if err := c.StartTLS(conf); err != nil {
			return 0, fmt.Errorf("starttls: %w", err)
		}
	}
	if s.Username != "" {
		if s.Password == "" {
			return 0, errors.New("sign-in: the password variable is not set")
		}
		if err := c.Auth(smtp.PlainAuth("", s.Username, s.Password, s.Host)); err != nil {
			return 0, fmt.Errorf("sign-in: %w", withoutText(err))
		}
	}
	if err := c.Mail(s.From); err != nil {
		return 0, fmt.Errorf("sender: %w", err)
	}
	refused := 0
	for _, to := range s.To {
		if rerr := c.Rcpt(to); rerr != nil {
			refused++
			err = rerr
		}
	}
	if refused == len(s.To) {
		return refused, fmt.Errorf("recipients: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return refused, fmt.Errorf("message: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return refused, fmt.Errorf("message: %w", err)
	}
	if err := w.Close(); err != nil {
		var said *textproto.Error
		if !errors.As(err, &said) {
			return refused, ErrUnconfirmed
		}
		return refused, fmt.Errorf("message: %w", err)
	}
	// The server has it. A failed goodbye must not send it again.
	_ = c.Quit()
	return refused, nil
}

// withoutText keeps the code of a refused sign-in and drops the server's
// words, which could repeat what it was sent.
func withoutText(err error) error {
	var p *textproto.Error
	if errors.As(err, &p) {
		return fmt.Errorf("the server answered %d", p.Code)
	}
	return errors.New("the server gave no valid answer")
}

func message(s Server, m Message) ([]byte, error) {
	var b bytes.Buffer
	for _, h := range [][2]string{
		{"From", s.From},
		{"To", strings.Join(s.To, ", ")},
		{"Subject", mime.QEncoding.Encode("utf-8", m.Subject)},
		{"Date", m.Date.Format(time.RFC1123Z)},
		{"Message-ID", "<" + m.ID + "@" + domainOf(s.From) + ">"},
		{"Auto-Submitted", "auto-generated"},
		{"MIME-Version", "1.0"},
		{"Content-Type", "text/plain; charset=utf-8"},
		{"Content-Transfer-Encoding", "quoted-printable"},
	} {
		if strings.ContainsAny(h[1], "\r\n\x00") {
			return nil, fmt.Errorf("message: the %s header holds a line break", h[0])
		}
		b.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	b.WriteString("\r\n")
	q := quotedprintable.NewWriter(&b)
	_, _ = q.Write([]byte(strings.ReplaceAll(m.Body, "\n", "\r\n")))
	_ = q.Close()
	return b.Bytes(), nil
}

// Address returns the bare address of a config value, "Name <a@b>" included.
func Address(v string) (string, error) {
	a, err := mail.ParseAddress(strings.TrimSpace(v))
	if err != nil || domainOf(a.Address) == "" || strings.ContainsFunc(a.Address, func(r rune) bool { return r <= ' ' || r > '~' || strings.ContainsRune(`"(),:;<>[\]`, r) }) {
		return "", fmt.Errorf("%q is not an email address", v)
	}
	return a.Address, nil
}

func domainOf(addr string) string { return addr[strings.LastIndexByte(addr, '@')+1:] }

func oneLine(s string) string {
	// A store may refuse text that is not UTF-8, and mail servers send any.
	s = strings.Join(strings.FieldsFunc(strings.ToValidUTF8(s, "?"), func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }), " ")
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "…"
	}
	return s
}
