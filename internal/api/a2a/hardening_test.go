package a2a

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	a2asdk "github.com/a2aproject/a2a-go/v2/a2a"
)

// TestServer_GRPCDisabledUnderHostPathTenancy pins the fail-closed gRPC
// gate: under host/path tenancy the routed tenant cannot be derived from
// the gRPC transport, so the binding must NOT be registered and the served
// card must NOT advertise it (otherwise a peer could spoof its tenant via
// the gRPC request body). REST + JSON-RPC remain.
func TestServer_GRPCDisabledUnderHostPathTenancy(t *testing.T) {
	for _, tenancy := range []string{"host", "path"} {
		srv := newTestServer(t, tenancy, "https://agents.example")
		if srv.grpcEnabled {
			t.Errorf("tenancy=%s: grpcEnabled=true, want false", tenancy)
		}
		if srv.grpc != nil {
			t.Errorf("tenancy=%s: gRPC handler built despite disabled binding", tenancy)
		}
		card := buildAgentCard(fixtureCard(), "https://agents.example", "", false, srv.grpcEnabled)
		if len(card.SupportedInterfaces) != 2 {
			t.Errorf("tenancy=%s: card advertises %d interfaces, want 2 (REST+JSON-RPC, no gRPC)", tenancy, len(card.SupportedInterfaces))
		}
		for _, iface := range card.SupportedInterfaces {
			if iface.ProtocolBinding == a2asdk.TransportProtocolGRPC {
				t.Errorf("tenancy=%s: card still advertises the gRPC interface", tenancy)
			}
		}
	}
}

// TestServer_GRPCEnabledUnderSingleTenant confirms the binding is served in
// none/single-tenant mode (the common deployment), with all 3 interfaces.
func TestServer_GRPCEnabledUnderSingleTenant(t *testing.T) {
	srv := newTestServer(t, "none", "https://agents.example")
	if !srv.grpcEnabled || srv.grpc == nil {
		t.Fatal("none tenancy must serve the gRPC binding")
	}
	card := buildAgentCard(fixtureCard(), "https://agents.example", "", false, srv.grpcEnabled)
	if len(card.SupportedInterfaces) != 3 {
		t.Errorf("none tenancy: card advertises %d interfaces, want 3", len(card.SupportedInterfaces))
	}
}

// TestCapBody_RejectsOversizedBody pins the unauthenticated-body cap: a
// body over maxA2ABodyBytes must fail the handler's read rather than being
// buffered in full. Regression-grade: without capBody, io.ReadAll succeeds.
func TestCapBody_RejectsOversizedBody(t *testing.T) {
	var readErr error
	h := (&Server{}).capBody(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, readErr = io.ReadAll(r.Body)
	}))
	body := bytes.NewReader(make([]byte, maxA2ABodyBytes+1))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/x", body))
	if readErr == nil {
		t.Fatal("capBody allowed an over-cap body to be read in full")
	}
}

// TestCapBody_AllowsUnderCapBody confirms a normal small body passes.
func TestCapBody_AllowsUnderCapBody(t *testing.T) {
	var n int
	h := (&Server{}).capBody(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		n = len(b)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/x", bytes.NewReader(make([]byte, 1024))))
	if n != 1024 {
		t.Errorf("read %d bytes, want 1024", n)
	}
}

// TestBinding_AStalledBodyIsCutOff: the SDK decodes the body before the peer
// is authenticated, so anyone may send one; a sender that stalls is answered
// once the read deadline passes instead of holding the connection.
func TestBinding_AStalledBodyIsCutOff(t *testing.T) {
	s := newTestServer(t, "none", "https://agents.example")
	s.bodyReadTimeout = 200 * time.Millisecond
	srv := httptest.NewServer(mountedHandler(s))
	defer srv.Close()
	for _, path := range []string{pathREST + "/message:send", pathJSONRPC} {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{\"a\":", path)
		// A safety net, not a measurement.
		_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Errorf("%s: no answer while the body is outstanding: %v", path, err)
		} else {
			resp.Body.Close()
		}
		conn.Close()
	}
}

// TestBinding_AStreamThatStartsLateIsNotCut: the end of a chunked body arrives
// after the JSON value the SDK's decoder stops at, and the run says nothing
// until the read deadline has passed. Its stream must still be served.
func TestBinding_AStreamThatStartsLateIsNotCut(t *testing.T) {
	const timeout = 300 * time.Millisecond
	s := &Server{bodyReadTimeout: timeout}
	srv := httptest.NewServer(s.capBody(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v map[string]any
		if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
			t.Error(err)
		}
		time.Sleep(2 * timeout)
		_, _ = io.WriteString(w, "first ")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
			_, _ = io.WriteString(w, "cut")
		case <-time.After(timeout):
			_, _ = io.WriteString(w, "second")
		}
	})))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n")
	time.Sleep(timeout / 6)
	fmt.Fprint(conn, "0\r\n\r\n")
	// A safety net, not a measurement.
	_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, err := io.ReadAll(resp.Body); err != nil || string(b) != "first second" || resp.Close {
		t.Fatalf("stream = %q, %v, connection closing: %v; want both parts and a connection to reuse", b, err, resp.Close)
	}
}
