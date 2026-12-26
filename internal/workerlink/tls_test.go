package workerlink

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClientTLS_RefusesACertificateWithoutItsKey(t *testing.T) {
	if _, err := ClientTLS("", "/w.crt", "", ""); err == nil || !strings.Contains(err.Error(), "needs its key") {
		t.Fatalf("err = %v, want one saying a certificate needs its key", err)
	}
}

func TestClientTLS_RefusesACAFileWithNoCertificate(t *testing.T) {
	ca := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(ca, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ClientTLS(ca, "", "", ""); err == nil || !strings.Contains(err.Error(), "no PEM certificate") {
		t.Fatalf("err = %v, want one saying the CA holds no PEM certificate", err)
	}
}

func TestClientTLS_SystemRootsAndTheServerNameWhenNoCAIsGiven(t *testing.T) {
	cfg, err := ClientTLS("", "", "", "conversion.internal")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RootCAs != nil || cfg.ServerName != "conversion.internal" || len(cfg.Certificates) != 0 {
		t.Fatalf("cfg = roots %v, name %q, %d certs", cfg.RootCAs, cfg.ServerName, len(cfg.Certificates))
	}
}

func TestServerTLS_RefusesAHalfWrittenCertificate(t *testing.T) {
	for _, c := range [][2]string{{"", ""}, {"/e.crt", ""}, {"", "/e.key"}} {
		if _, err := ServerTLS(c[0], c[1], ""); err == nil {
			t.Errorf("ServerTLS(%q, %q): no error", c[0], c[1])
		}
	}
}

// selfSigned writes a certificate for localhost and its key.
func selfSigned(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "e.crt"), filepath.Join(dir, "e.key")
	for f, b := range map[string]*pem.Block{certFile: {Type: "CERTIFICATE", Bytes: der}, keyFile: {Type: "PRIVATE KEY", Bytes: kb}} {
		if err := os.WriteFile(f, pem.EncodeToMemory(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return certFile, keyFile
}

func handshake(t *testing.T, server, client *tls.Config) (tls.ConnectionState, error) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	srv, cli := tls.Server(a, server), tls.Client(b, client)
	go func() {
		if srv.Handshake() != nil {
			_ = a.Close()
		}
	}()
	err := cli.Handshake()
	return cli.ConnectionState(), err
}

// The worker link carries tokens and files, which an attacker may record today
// to open with a quantum computer later: its key exchange must be the
// post-quantum hybrid (RFC JD), and a peer that cannot do TLS 1.3 is refused.
func TestWorkerLinkTLS_UsesThePostQuantumKeyExchange(t *testing.T) {
	cert, key := selfSigned(t)
	server, err := ServerTLS(cert, key, "")
	if err != nil {
		t.Fatal(err)
	}
	client, err := ClientTLS(cert, "", "", "localhost")
	if err != nil {
		t.Fatal(err)
	}
	client.NextProtos = []string{"h2"}
	st, err := handshake(t, server, client)
	if err != nil {
		t.Fatal(err)
	}
	if st.Version != tls.VersionTLS13 || st.CurveID != tls.X25519MLKEM768 {
		t.Errorf("negotiated %s with %s, want TLS 1.3 with X25519MLKEM768", tls.VersionName(st.Version), st.CurveID)
	}
	old := client.Clone()
	old.MinVersion, old.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	if _, err := handshake(t, server, old); err == nil {
		t.Error("the endpoint accepted TLS 1.2")
	}
	oldServer := server.Clone()
	oldServer.MinVersion, oldServer.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	if _, err := handshake(t, oldServer, client); err == nil {
		t.Error("the worker accepted TLS 1.2")
	}
}
