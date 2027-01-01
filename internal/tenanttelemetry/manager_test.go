package tenanttelemetry

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialtest"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// collector is an OTLP/HTTP collector over TLS that counts the spans it is
// sent and keeps the headers they came with.
type collector struct {
	srv *httptest.Server

	mu      sync.Mutex
	spans   int
	headers []http.Header
	refuse  bool
	// paths counts the requests by URL path (/v1/traces, /v1/metrics).
	paths map[string]int
}

func newCollector(t *testing.T) *collector {
	t.Helper()
	c := &collector{paths: map[string]int{}}
	c.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.headers = append(c.headers, r.Header.Clone())
		c.paths[r.URL.Path]++
		if c.refuse {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "denied "+r.Header.Get("Authorization"))
			return
		}
		if r.URL.Path != "/v1/traces" {
			w.Header().Set("Content-Type", "application/x-protobuf")
			return
		}
		var req coltracepb.ExportTraceServiceRequest
		_ = proto.Unmarshal(body, &req)
		for _, rs := range req.GetResourceSpans() {
			for _, ss := range rs.GetScopeSpans() {
				c.spans += len(ss.GetSpans())
			}
		}
		out, _ := proto.Marshal(&coltracepb.ExportTraceServiceResponse{})
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(out)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *collector) lastAuth() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.headers) == 0 {
		return ""
	}
	return c.headers[len(c.headers)-1].Get("Authorization")
}

func (c *collector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.spans
}

// requests counts the requests to path.
func (c *collector) requests(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paths[path]
}

type fixture struct {
	st     teststore.Store
	engine *credential.Engine
	router *lcotel.TenantRouter
	m      *Manager
	now    time.Time
	tls    *tls.Config
}

func loopbackDial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

func newFixture(t *testing.T, cfg Config, tlsFrom *collector) *fixture {
	t.Helper()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer, err := credential.NewSealer(base64.StdEncoding.EncodeToString(make([]byte, 32)), "")
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{st: st, engine: credential.NewEngine(st, sealer), now: time.Now().UTC()}
	f.router = lcotel.NewTenantRouter(lcotel.TenantRouterConfig{ScheduleDelay: 20 * time.Millisecond, ExportTimeout: 2 * time.Second,
		MetricInterval: 20 * time.Millisecond})
	t.Cleanup(func() { _ = f.router.Shutdown(context.Background()) })
	if tlsFrom != nil {
		f.tls = tlsFrom.srv.Client().Transport.(*http.Transport).TLSClientConfig
	}
	if cfg.MaxRatio == 0 {
		cfg.MaxRatio = 1
	}
	cfg.Enabled = true
	f.m, err = New(Deps{
		Config: cfg, Store: st, Credentials: f.engine, Router: f.router, Dial: loopbackDial,
		Now: func() time.Time { return f.now }, TLSConfig: f.tls, ServiceVersion: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// put checks and stores a policy, as the connector does.
func (f *fixture) put(ctx context.Context, tenant string, in PolicyInput, by string) (store.TenantTelemetryPolicyRow, error) {
	row, err := f.m.Check(ctx, tenant, in)
	if err != nil {
		return row, err
	}
	return f.m.Store(ctx, row, by)
}

// cred stores a tenant-scope credential; urls nil leaves it unrestricted.
func (f *fixture) cred(t *testing.T, tenant, scope, scopeID, name, value string, urls []string, expires *time.Time) {
	t.Helper()
	var allowed *[]string
	if urls != nil {
		allowed = &urls
	}
	if _, err := f.engine.PutInline(context.Background(), credential.Identity{TenantID: tenant, Scope: scope, ScopeID: scopeID, Name: name}, value, expires, allowed, nil); err != nil {
		t.Fatal(err)
	}
}

func ratio(r float64) *float64 { return &r }

func TestManagerPut_RefusesWhatTheOperatorOrTheCredentialDoesNotAllow(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{AllowedHosts: []string{"127.0.0.1", "*.collector.example"}, MaxRatio: 0.5}, c)
	ctx := context.Background()
	ep := c.srv.URL
	f.cred(t, "acme", "tenant", "", "bound", "authorization=Bearer abcdefgh", []string{ep}, nil)
	f.cred(t, "acme", "tenant", "", "anywhere", "authorization=Bearer abcdefgh", nil, nil)
	f.cred(t, "acme", "tenant", "", "elsewhere", "authorization=Bearer abcdefgh", []string{"https://other.example"}, nil)
	f.cred(t, "beta", "tenant", "", "theirs", "authorization=Bearer abcdefgh", []string{ep}, nil)
	f.cred(t, "acme", "user", "alice", "mine", "authorization=Bearer abcdefgh", []string{ep}, nil)
	f.cred(t, "acme", "tenant", "", "old", "authorization=Bearer abcdefgh", []string{ep}, nil)
	credentialtest.Expire(t, f.st, credential.Identity{TenantID: "acme", Scope: "tenant", Name: "old"}, time.Now().Add(-time.Hour))
	f.cred(t, "acme", "tenant", "", "framing", "host=evil.example", []string{ep}, nil)
	f.cred(t, "acme", "tenant", "", "notheaders", "just a token", []string{ep}, nil)
	f.cred(t, "acme", "tenant", "", "tracesonly", "authorization=Bearer abcdefgh", []string{ep + "/v1/traces"}, nil)

	cases := map[string]PolicyInput{
		"http without the lab override":      {Endpoint: strings.Replace(ep, "https://", "http://", 1)},
		"host the operator does not allow":   {Endpoint: "https://otel.attacker.example"},
		"bare suffix of an allowed wildcard": {Endpoint: "https://collector.example"},
		"user info":                          {Endpoint: strings.Replace(ep, "https://", "https://u:p@", 1)},
		"query":                              {Endpoint: ep + "/?token=x"},
		"no endpoint":                        {},
		"unknown protocol":                   {Endpoint: ep, Protocol: "zipkin"},
		"grpc with a path":                   {Endpoint: ep + "/v1", Protocol: "grpc"},
		"credential bound to traces only":    {Endpoint: ep, HeadersCredential: "tracesonly", Signals: []string{"traces", "metrics"}},
		"unknown signal":                     {Endpoint: ep, Signals: []string{"logs"}},
		"content capture on, operator off":   {Endpoint: ep, ContentCapture: "on"},
		"content capture always":             {Endpoint: ep, ContentCapture: "always"},
		"ratio over one":                     {Endpoint: ep, SamplerRatio: ratio(1.5)},
		"ratio below zero":                   {Endpoint: ep, SamplerRatio: ratio(-0.1)},
		"ratio above the operator cap":       {Endpoint: ep, SamplerRatio: ratio(0.75)},
		"credential not bound to anything":   {Endpoint: ep, HeadersCredential: "anywhere"},
		"credential bound elsewhere":         {Endpoint: ep, HeadersCredential: "elsewhere"},
		"missing credential":                 {Endpoint: ep, HeadersCredential: "nope"},
		"another tenant's credential":        {Endpoint: ep, HeadersCredential: "theirs"},
		"a user's credential":                {Endpoint: ep, HeadersCredential: "mine"},
		"expired credential":                 {Endpoint: ep, HeadersCredential: "old"},
		"framing header in the block":        {Endpoint: ep, HeadersCredential: "framing"},
		"value that is not a header block":   {Endpoint: ep, HeadersCredential: "notheaders"},
		"credential name with a slash":       {Endpoint: ep, HeadersCredential: "a/b"},
	}
	for name, in := range cases {
		if _, err := f.put(ctx, "acme", in, "ops"); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		} else if strings.Contains(err.Error(), "abcdefgh") {
			t.Errorf("%s: the refusal quotes the credential value: %v", name, err)
		}
	}
	if _, err := f.put(ctx, "", PolicyInput{Endpoint: ep}, "ops"); !errors.Is(err, ErrInvalid) {
		t.Errorf("a policy for no tenant: err = %v", err)
	}
	if rows, _ := f.st.TenantTelemetryPolicyList(ctx); len(rows) != 0 {
		t.Errorf("refused writes stored %d rows", len(rows))
	}
	if got := f.router.Tenants(); len(got) != 0 {
		t.Errorf("refused writes set destinations %v", got)
	}

	row, err := f.put(ctx, "acme", PolicyInput{Endpoint: ep + "/", HeadersCredential: "bound", SamplerRatio: ratio(0.5)}, "ops")
	if err != nil {
		t.Fatalf("a good policy: %v", err)
	}
	if row.Endpoint != ep || row.Protocol != "http/protobuf" || len(row.Signals) != 1 || row.SamplerRatio != 0.5 || row.UpdatedBy != "ops" {
		t.Errorf("stored %+v", row)
	}
	if got := f.router.Tenants(); len(got) != 1 || got[0] != "acme" {
		t.Errorf("destinations = %v, want acme", got)
	}
}

func TestManagerPut_HTTPEndpointNeedsTheLabOverrideAndNoCredential(t *testing.T) {
	f := newFixture(t, Config{AllowHTTP: true}, nil)
	if _, err := f.put(context.Background(), "acme", PolicyInput{Endpoint: "http://collector.lab:4318"}, "ops"); err != nil {
		t.Fatalf("lab http endpoint: %v", err)
	}
}

func TestManagerTest_SendsThroughTheRealPipelineAndScrubsFailures(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{}, c)
	ctx := context.Background()
	const token = "Bearer tok-0123456789"
	f.cred(t, "acme", "tenant", "", "otel", "authorization="+token, []string{c.srv.URL}, nil)
	if err := f.m.Test(ctx, "acme"); !errors.Is(err, ErrInvalid) {
		t.Errorf("test with no policy: %v", err)
	}
	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, HeadersCredential: "otel"}, "ops"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Test(ctx, "acme"); err != nil {
		t.Fatalf("test against a working collector: %v", err)
	}
	if c.count() != 1 || c.lastAuth() != token {
		t.Fatalf("collector got %d spans, auth %q", c.count(), c.lastAuth())
	}
	c.mu.Lock()
	c.refuse = true
	c.mu.Unlock()
	f.now = f.now.Add(TestInterval)
	err := f.m.Test(ctx, "acme")
	if err == nil || err.Error() != "http_401" {
		t.Fatalf("test against a refusing collector: %v, want the category http_401 alone", err)
	}
}

// A test is an outbound request a tenant triggers at will: one per tenant per
// TestInterval on each replica.
func TestManagerTest_IsLimitedToOnePerTenantPerInterval(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{}, c)
	ctx := context.Background()
	for _, tenant := range []string{"acme", "beta"} {
		if _, err := f.put(ctx, tenant, PolicyInput{Endpoint: c.srv.URL}, "ops"); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.m.Test(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Test(ctx, "acme"); !errors.Is(err, ErrRateLimited) {
		t.Errorf("a second test at once: %v, want ErrRateLimited", err)
	}
	if err := f.m.Test(ctx, "beta"); err != nil {
		t.Errorf("another tenant's test was held by acme's: %v", err)
	}
	f.now = f.now.Add(TestInterval)
	if err := f.m.Test(ctx, "acme"); err != nil {
		t.Errorf("a test after the interval: %v", err)
	}
	if n := c.count(); n != 3 {
		t.Errorf("the collector got %d test spans, want 3", n)
	}
}

func TestManager_DialGuardRefusesPrivateAndMetadataAddresses(t *testing.T) {
	// The real guard, as the binary builds it: no private address allowed.
	guard := netguard.GuardedDialContext(false, nil)
	for _, ep := range []string{
		"http://localhost:4318",  // a name that resolves to loopback at dial time
		"http://127.0.0.1:4318",  // loopback literal
		"http://169.254.169.254", // cloud metadata
		"http://10.0.0.7:4318",   // private range
		"http://[::1]:4318",      // IPv6 loopback
	} {
		f := newFixture(t, Config{AllowHTTP: true}, nil)
		f.m.dial = guard
		if _, err := f.put(context.Background(), "acme", PolicyInput{Endpoint: ep}, "ops"); err != nil {
			t.Fatalf("%s: the PUT checks no address, the dial does: %v", ep, err)
		}
		err := f.m.Test(context.Background(), "acme")
		if err == nil {
			t.Errorf("%s: a test export reached it", ep)
			continue
		}
		if !strings.Contains(err.Error(), "blocked") {
			t.Errorf("%s: refused for another reason: %v", ep, err)
		}
	}
}

func TestManagerRefresh_PicksUpARotatedOrRemovedCredential(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{}, c)
	ctx := context.Background()
	f.cred(t, "acme", "tenant", "", "otel", "authorization=Bearer first-value", []string{c.srv.URL}, nil)
	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, HeadersCredential: "otel"}, "ops"); err != nil {
		t.Fatal(err)
	}
	export := func() {
		t.Helper()
		if err := endOneSpan(f.router, "acme"); err != nil {
			t.Fatal(err)
		}
	}
	export()
	waitFor(t, func() bool { return c.lastAuth() == "Bearer first-value" })

	// Rotated: the refresh sees the credential row change and rebuilds.
	f.now = f.now.Add(time.Second)
	f.cred(t, "acme", "tenant", "", "otel", "authorization=Bearer second-value", []string{c.srv.URL}, nil)
	if err := f.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	export()
	waitFor(t, func() bool { return c.lastAuth() == "Bearer second-value" })

	// Removed: the export stops and the status says why.
	if _, _, err := f.engine.Delete(ctx, credential.Identity{TenantID: "acme", Scope: "tenant", Name: "otel"}); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.router.Tenants(); len(got) != 0 {
		t.Errorf("destinations after the credential went: %v", got)
	}
	if st := f.m.Status("acme"); !strings.Contains(st.ApplyError, "not a credential of this tenant") {
		t.Errorf("status = %+v", st)
	}

	// The policy deleted on another replica (straight in the store): the
	// refresh removes what this one still had.
	f.cred(t, "acme", "tenant", "", "otel", "authorization=Bearer third-value", []string{c.srv.URL}, nil)
	if err := f.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.router.Tenants(); len(got) != 1 {
		t.Fatalf("destinations after the credential came back: %v", got)
	}
	if _, err := f.st.TenantTelemetryPolicyDelete(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.router.Tenants(); len(got) != 0 {
		t.Errorf("destinations after the policy went: %v", got)
	}
}

func TestManagerRefresh_StopsWhenTheCredentialExpires(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{}, c)
	ctx := context.Background()
	// The credential store keeps the wall clock, so the expiry is a real
	// moment shortly ahead, and nothing about the row changes when it passes.
	exp := time.Now().Add(300 * time.Millisecond)
	f.cred(t, "acme", "tenant", "", "otel", "authorization=Bearer abcdefgh", []string{c.srv.URL}, &exp)
	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, HeadersCredential: "otel"}, "ops"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Refresh(ctx); err != nil || len(f.router.Tenants()) != 1 {
		t.Fatalf("before the expiry: err=%v destinations=%v", err, f.router.Tenants())
	}
	time.Sleep(time.Until(exp) + 50*time.Millisecond)
	f.now = time.Now()
	if err := f.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.router.Tenants(); len(got) != 0 {
		t.Errorf("an expired credential still exports: %v", got)
	}
	if st := f.m.Status("acme"); !strings.Contains(st.ApplyError, "expired") {
		t.Errorf("status = %+v", st)
	}
}

func TestManagerPut_EmptySignalsMeanTraces(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{}, c)
	row, err := f.put(context.Background(), "acme", PolicyInput{Endpoint: c.srv.URL, Signals: []string{}}, "ops")
	if err != nil {
		t.Fatal(err)
	}
	if len(row.Signals) != 1 || row.Signals[0] != SignalTraces {
		t.Errorf("signals = %v, want [traces]", row.Signals)
	}
	if got := f.router.Tenants(); len(got) != 1 {
		t.Errorf("destinations = %v", got)
	}
}

func TestManagerRefresh_AMetricsOnlyRowRoutesNoSpans(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{}, c)
	if err := f.st.TenantTelemetryPolicyPut(context.Background(), store.TenantTelemetryPolicyRow{
		TenantID: "acme", Endpoint: c.srv.URL, Protocol: "http/protobuf", Signals: []string{"metrics"}, SamplerRatio: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.router.Tenants(); len(got) != 1 {
		t.Fatalf("destinations = %v, want acme's", got)
	}
	if err := endOneSpan(f.router, "acme"); err != nil {
		t.Fatal(err)
	}
	if n := c.requests("/v1/traces"); n != 0 {
		t.Errorf("a metrics-only row exported %d span batches", n)
	}
}

func TestManagerRefresh_ARowWithNoSignalExportsNothing(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{}, c)
	if err := f.st.TenantTelemetryPolicyPut(context.Background(), store.TenantTelemetryPolicyRow{
		TenantID: "acme", Endpoint: c.srv.URL, Protocol: "http/protobuf", Signals: []string{}, SamplerRatio: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.router.Tenants(); len(got) != 0 {
		t.Errorf("a row with no signal exports: %v", got)
	}
}

// withTenantSeries installs in-process metrics holding a series of tenant.
func withTenantSeries(t *testing.T, tenants ...string) {
	t.Helper()
	restore, err := lcotel.SetMetricsForTest(false, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	for _, tenant := range tenants {
		lcotel.RecordUsage(context.Background(), lcotel.UsageRecord{Tenant: tenant, Provider: "p", Model: "m", Key: "tenant", Input: 1})
	}
}

func TestManager_AMetricsPolicyPushesWithItsHeadersUntilDeleted(t *testing.T) {
	withTenantSeries(t, "acme")
	c := newCollector(t)
	f := newFixture(t, Config{}, c)
	ctx := context.Background()
	ep := c.srv.URL
	f.cred(t, "acme", "tenant", "", "tracesonly", "authorization=Bearer t-only-value", []string{ep + "/v1/traces"}, nil)
	f.cred(t, "acme", "tenant", "", "both", "authorization=Bearer both-value", []string{ep}, nil)
	// Bound to the traces path, the credential serves traces only.
	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: ep, HeadersCredential: "tracesonly"}, "ops"); err != nil {
		t.Fatalf("traces with a traces-bound credential: %v", err)
	}
	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: ep, HeadersCredential: "tracesonly", Signals: []string{SignalMetrics}}, "ops"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "/v1/metrics") {
		t.Fatalf("metrics with a traces-bound credential: err = %v, want refused naming the metrics URL", err)
	}
	row, err := f.put(ctx, "acme", PolicyInput{Endpoint: ep, HeadersCredential: "both", Signals: []string{SignalMetrics, SignalTraces}}, "ops")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(row.Signals, ",") != "metrics,traces" {
		t.Errorf("stored signals %v", row.Signals)
	}
	// The collector holds the push before the exporter has its answer: wait
	// for the status too.
	waitFor(t, func() bool { return c.requests("/v1/metrics") >= 1 && !f.m.Status("acme").LastSuccessAt.IsZero() })
	if got := c.lastAuth(); got != "Bearer both-value" {
		t.Errorf("the push carried authorization %q, want the tenant's", got)
	}
	if st := f.m.Status("acme"); st.LastError != "" {
		t.Errorf("status = %+v", st)
	}
	if _, err := f.m.Delete(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond) // an interval that read the policy ends
	n := c.requests("/v1/metrics")
	time.Sleep(150 * time.Millisecond)
	if got := c.requests("/v1/metrics"); got != n {
		t.Errorf("%d pushes after the policy was deleted", got-n)
	}
}

func TestManager_DialGuardRefusesAPrivateAddressForAMetricPush(t *testing.T) {
	withTenantSeries(t, "acme")
	f := newFixture(t, Config{AllowHTTP: true}, nil)
	f.m.dial = netguard.GuardedDialContext(false, nil)
	if _, err := f.put(context.Background(), "acme", PolicyInput{Endpoint: "http://127.0.0.1:4318", Signals: []string{SignalMetrics}}, "ops"); err != nil {
		t.Fatal(err)
	}
	// The interval's push is refused at the dial ...
	waitFor(t, func() bool { return f.m.Status("acme").LastError == "metrics: blocked" })
	// ... and so is the test.
	if err := f.m.Test(context.Background(), "acme"); err == nil || err.Error() != "metrics: blocked" {
		t.Errorf("test = %v, want metrics: blocked", err)
	}
}

// memBackplane delivers every publish to every other subscriber, as the
// Postgres backplane does between replicas.
type memBackplane struct {
	mu   sync.Mutex
	subs []chan coord.Event
}

func (b *memBackplane) Publish(_ context.Context, topic string, payload []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, ch := range b.subs {
		ch <- coord.Event{Topic: topic, Payload: payload}
	}
	return nil
}

func (b *memBackplane) Subscribe(ctx context.Context, topic string) (<-chan coord.Event, error) {
	ch := make(chan coord.Event, 16)
	b.mu.Lock()
	b.subs = append(b.subs, ch)
	b.mu.Unlock()
	go func() { <-ctx.Done() }()
	return ch, nil
}

func (b *memBackplane) Close() error { return nil }

func TestManager_AWriteOnOneReplicaReachesAnotherOverTheBackplane(t *testing.T) {
	c := newCollector(t)
	a := newFixture(t, Config{}, c)
	// Replica b shares a's store, with a router of its own.
	b := &fixture{st: a.st, engine: a.engine, now: a.now}
	b.router = lcotel.NewTenantRouter(lcotel.TenantRouterConfig{})
	t.Cleanup(func() { _ = b.router.Shutdown(context.Background()) })
	var err error
	b.m, err = New(Deps{Config: Config{Enabled: true, MaxRatio: 1}, Store: a.st, Credentials: a.engine, Router: b.router, Dial: loopbackDial, TLSConfig: a.tls})
	if err != nil {
		t.Fatal(err)
	}
	bp := &memBackplane{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b.m.Subscribe(ctx, bp); err != nil {
		t.Fatal(err)
	}
	a.m.SetBackplane(bp)
	if _, err := a.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL}, "ops"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(b.router.Tenants()) == 1 })
	if _, err := a.m.Delete(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(b.router.Tenants()) == 0 })

	// A write whose message was lost is read once the topic resyncs.
	a.m.SetBackplane(nil)
	if _, err := a.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL}, "ops"); err != nil {
		t.Fatal(err)
	}
	bp.subs[0] <- coord.Event{Resync: true}
	waitFor(t, func() bool { return len(b.router.Tenants()) == 1 })
}

func TestConfigFromEnv_GateOffReadsNothingElse(t *testing.T) {
	env := map[string]string{"LOOMCYCLE_TENANT_TELEMETRY_MAX_RATIO": "nonsense"}
	cfg, err := ConfigFromEnv(func(k string) string { return env[k] }, nil)
	if err != nil || cfg.Enabled {
		t.Fatalf("gate off: cfg=%+v err=%v", cfg, err)
	}
	env["LOOMCYCLE_TENANT_TELEMETRY"] = "1"
	if _, err := ConfigFromEnv(func(k string) string { return env[k] }, nil); err == nil {
		t.Error("gate on: a bad ratio passed")
	}
	env["LOOMCYCLE_TENANT_TELEMETRY_MAX_RATIO"] = "0.25"
	cfg, err = ConfigFromEnv(func(k string) string { return env[k] }, []string{"grafana.net", "*.otel.example"})
	if err != nil || !cfg.Enabled || cfg.MaxRatio != 0.25 || cfg.QueueSize != lcotel.DefaultTenantQueueSize || cfg.MaxPipelines != lcotel.DefaultTenantMaxPipelines ||
		len(cfg.AllowedHosts) != 2 || cfg.AllowedHosts[0] != "grafana.net" {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
}

func TestHostAllowed_ExactOrUnderASuffix(t *testing.T) {
	list := []string{"otel.example.com", "*.grafana.net"}
	for host, want := range map[string]bool{
		"otel.example.com": true, "OTEL.example.com": true, "x.otel.example.com": false,
		"a.grafana.net": true, "a.b.grafana.net": true, "grafana.net": false, "evilgrafana.net": false,
	} {
		if got := hostAllowed(list, host); got != want {
			t.Errorf("%s: %v, want %v", host, got, want)
		}
	}
	if !hostAllowed(nil, "anything.example") {
		t.Error("an empty list must admit every host")
	}
}

// endOneSpan ends one sampled span of tenant on a provider whose only
// processor is r, and flushes r.
func endOneSpan(r *lcotel.TenantRouter, tenant string) error {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(r))
	_, s := tp.Tracer("t").Start(context.Background(), "work", trace.WithAttributes(attribute.String(lcotel.AttrTenant, tenant)))
	s.End()
	return r.ForceFlush(context.Background())
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// faultyCredentials fails every resolution with an error naming internals.
type faultyCredentials struct{}

const faultMarker = "MARKER-pg-10.0.3.4:5432-relation-credential_defs"

func (faultyCredentials) ResolveFor(context.Context, string, string, string, string, string) (credential.Resolved, bool, error) {
	return credential.Resolved{}, false, errors.New(faultMarker)
}

func TestManager_ACredentialFaultReachesTheTenantOnlyAsAGenericLine(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{}, c)
	ctx := context.Background()
	// Stored directly: the write path would have refused it.
	if err := f.st.TenantTelemetryPolicyPut(ctx, store.TenantTelemetryPolicyRow{
		TenantID: "acme", Endpoint: c.srv.URL, Protocol: "http/protobuf", HeadersCredential: "otel", Signals: []string{"traces"}, SamplerRatio: 1,
	}); err != nil {
		t.Fatal(err)
	}
	f.m.creds = faultyCredentials{}
	err := f.m.Test(ctx, "acme")
	if err == nil {
		t.Fatal("a credential fault passed the test")
	}
	if got := PublicError("acme", err); strings.Contains(got, "MARKER") || got != genericTestError {
		t.Errorf("test error shown to the tenant: %q", got)
	}
	if err := f.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if st := f.m.Status("acme"); strings.Contains(st.ApplyError, "MARKER") || st.ApplyError != genericApplyError {
		t.Errorf("status shown to the tenant: %q", st.ApplyError)
	}
	// What the tenant may read still reads: a refusal in its own words, an
	// exporter failure as the exporter (scrubbed) put it.
	if got := PublicError("acme", invalid("endpoint must use https")); got != "endpoint must use https" {
		t.Errorf("a refusal: %q", got)
	}
}

// A stored row is held to the operator's rules as they are now, not as they
// were when it was written: one restored from another deployment, or written
// before the operator narrowed its host list, is not exported.
func TestManagerRefresh_AStoredRowTheRulesNowRefuseIsNotExported(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{AllowedHosts: []string{"otel.allowed.example"}}, c)
	ctx := context.Background()
	if err := f.st.TenantTelemetryPolicyPut(ctx, store.TenantTelemetryPolicyRow{
		TenantID: "acme", Endpoint: c.srv.URL, Protocol: "http/protobuf", Signals: []string{"traces"}, SamplerRatio: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.router.Tenants(); len(got) != 0 {
		t.Errorf("a row the host list refuses exports: %v", got)
	}
	if st := f.m.Status("acme"); !strings.Contains(st.ApplyError, "policy no longer valid: endpoint host") || !strings.Contains(st.ApplyError, "not one the operator allows") {
		t.Errorf("status = %+v", st)
	}
	if err := f.m.Test(ctx, "acme"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "policy no longer valid") {
		t.Errorf("test of a row the rules now refuse: %v", err)
	}
	if c.count() != 0 {
		t.Errorf("the collector got %d spans", c.count())
	}
}

// The operator tightens its rules after a policy was set: the http lab
// override taken away, and the ratio cap lowered. Neither row exports any
// more, the test refuses, and the status says why.
func TestManager_ATighterRuleStopsAPolicySetUnderALooserOne(t *testing.T) {
	c := newCollector(t)
	loose := newFixture(t, Config{AllowHTTP: true}, c)
	ctx := context.Background()
	if _, err := loose.put(ctx, "lab", PolicyInput{Endpoint: "http://collector.lab.example:4318"}, "ops"); err != nil {
		t.Fatal(err)
	}
	if _, err := loose.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, SamplerRatio: ratio(0.9)}, "ops"); err != nil {
		t.Fatal(err)
	}
	// The same store, read by a replica booted under the tighter rules.
	strict := &fixture{st: loose.st, engine: loose.engine, now: loose.now, tls: loose.tls}
	strict.router = lcotel.NewTenantRouter(lcotel.TenantRouterConfig{})
	t.Cleanup(func() { _ = strict.router.Shutdown(context.Background()) })
	var err error
	strict.m, err = New(Deps{Config: Config{Enabled: true, MaxRatio: 0.5}, Store: loose.st, Credentials: loose.engine,
		Router: strict.router, Dial: loopbackDial, TLSConfig: loose.tls})
	if err != nil {
		t.Fatal(err)
	}
	if err := strict.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := strict.router.Tenants(); len(got) != 0 {
		t.Errorf("pipelines under the tighter rules: %v", got)
	}
	for tenant, why := range map[string]string{"lab": "endpoint must use https", "acme": "sampler_ratio may be at most 0.5"} {
		if st := strict.m.Status(tenant); !strings.Contains(st.ApplyError, "policy no longer valid: "+why) {
			t.Errorf("%s status = %q", tenant, st.ApplyError)
		}
		if err := strict.m.Test(ctx, tenant); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), why) {
			t.Errorf("%s test: %v", tenant, err)
		}
	}
	if c.count() != 0 {
		t.Errorf("the collector got %d spans", c.count())
	}
}

// listHookStore runs hook after reading the policy list and before handing it
// back: a write that lands while a refresh is between its read and its apply.
type listHookStore struct {
	teststore.Store
	hook func()
}

func (s *listHookStore) TenantTelemetryPolicyList(ctx context.Context) ([]store.TenantTelemetryPolicyRow, error) {
	rows, err := s.Store.TenantTelemetryPolicyList(ctx)
	if h := s.hook; h != nil {
		s.hook = nil
		h()
	}
	return rows, err
}

// A refresh that read the policies before a delete must not apply the deleted
// row after the delete took effect: spans would go to a collector the tenant
// removed until the next refresh.
func TestManagerRefresh_ARowReadBeforeADeleteIsNotAppliedAfterIt(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{}, c)
	ctx := context.Background()
	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL}, "ops"); err != nil {
		t.Fatal(err)
	}
	hs := &listHookStore{Store: f.st}
	m, err := New(Deps{Config: Config{Enabled: true, MaxRatio: 1}, Store: hs, Router: f.router, Dial: loopbackDial, TLSConfig: f.tls})
	if err != nil {
		t.Fatal(err)
	}
	hs.hook = func() {
		if _, err := m.Delete(ctx, "acme"); err != nil {
			t.Error(err)
		}
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.router.Tenants(); len(got) != 0 {
		t.Errorf("a refresh re-applied a policy deleted while it ran: destinations %v", got)
	}
}

// flakyCredentials fails its first resolution with a fault (not a refusal),
// then resolves.
type flakyCredentials struct {
	inner Credentials
	fails int
}

func (c *flakyCredentials) ResolveFor(ctx context.Context, tenant, agent, user, name, target string) (credential.Resolved, bool, error) {
	if c.fails > 0 {
		c.fails--
		return credential.Resolved{}, false, errors.New("store: connection reset")
	}
	return c.inner.ResolveFor(ctx, tenant, agent, user, name, target)
}

// A transient fault while applying a policy is retried at the next refresh;
// nothing about the row changed, but the export must not stay off for good.
func TestManagerRefresh_RetriesAPolicyATransientFaultLeftOff(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{}, c)
	ctx := context.Background()
	f.cred(t, "acme", "tenant", "", "otel", "authorization=Bearer abcdefgh", []string{c.srv.URL}, nil)
	if err := f.st.TenantTelemetryPolicyPut(ctx, store.TenantTelemetryPolicyRow{
		TenantID: "acme", Endpoint: c.srv.URL, Protocol: "http/protobuf", HeadersCredential: "otel", Signals: []string{"traces"}, SamplerRatio: 1,
	}); err != nil {
		t.Fatal(err)
	}
	f.m.creds = &flakyCredentials{inner: f.engine, fails: 1}
	if err := f.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.router.Tenants(); len(got) != 0 {
		t.Fatalf("exporting despite the fault: %v", got)
	}
	if err := f.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.router.Tenants(); len(got) != 1 {
		t.Errorf("the next refresh left the export off after a transient fault: %v (status %+v)", got, f.m.Status("acme"))
	}
}

func maxChars(n int) *int { return &n }

func TestManagerPut_ContentCaptureNeedsTheOperatorGate(t *testing.T) {
	c := newCollector(t)
	ctx := context.Background()
	off := newFixture(t, Config{}, c)
	_, err := off.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, ContentCapture: "on"}, "ops")
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "operator has not turned it on") {
		t.Fatalf("gate off: err = %v, want a refusal naming the operator's gate", err)
	}

	on := newFixture(t, Config{ContentCapture: true}, c)
	for _, bad := range []int{lcotel.MinContentMaxChars - 1, lcotel.MaxContentMaxChars + 1, -5} {
		if _, err := on.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, ContentCapture: "on", ContentMaxChars: maxChars(bad)}, "ops"); !errors.Is(err, ErrInvalid) {
			t.Errorf("content_max_chars %d: err = %v, want ErrInvalid", bad, err)
		}
	}
	row, err := on.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, ContentCapture: "on"}, "ops")
	if err != nil || row.ContentCapture != ContentCaptureOn || row.ContentMaxChars != lcotel.DefaultContentMaxChars {
		t.Fatalf("gate on: row = %+v err = %v, want capture on at the default length", row, err)
	}
	row, err = on.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL}, "ops")
	if err != nil || row.ContentCapture != ContentCaptureOff {
		t.Fatalf("no capture asked: row = %+v err = %v, want off", row, err)
	}
}

func TestManagerContentCaptureFor_OnlyWhileExportedWithCaptureOnAndOnRecord(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{ContentCapture: true}, c)
	ctx := context.Background()
	if _, ok := f.m.ContentCaptureFor(ctx, "acme"); ok {
		t.Fatal("no policy: captures")
	}
	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, ContentCapture: "on", ContentMaxChars: maxChars(2048)}, "ops"); err != nil {
		t.Fatal(err)
	}
	start := f.now
	n, ok := f.m.ContentCaptureFor(ctx, "acme")
	if !ok || n != 2048 {
		t.Fatalf("capture on: (%d, %v), want (2048, true)", n, ok)
	}
	if _, ok := f.m.ContentCaptureFor(ctx, "beta"); ok {
		t.Error("another tenant captures")
	}
	rec, err := f.st.TenantTelemetryContentExportGet(ctx, "acme")
	if err != nil || !rec.FirstAt.Equal(start) || !rec.LastAt.Equal(start) {
		t.Fatalf("record = %+v err = %v, want first = last = %v", rec, err, start)
	}
	// Within the interval nothing is written; past it the record moves, in
	// the background once a first write is on record.
	f.now = start.Add(ContentMarkInterval / 2)
	f.m.ContentCaptureFor(ctx, "acme")
	if rec, _ := f.st.TenantTelemetryContentExportGet(ctx, "acme"); !rec.LastAt.Equal(start) {
		t.Errorf("a capture within the interval moved the record to %v", rec.LastAt)
	}
	f.now = start.Add(2 * ContentMarkInterval)
	if _, ok := f.m.ContentCaptureFor(ctx, "acme"); !ok {
		t.Fatal("past the interval: the run does not capture")
	}
	waitRecord(t, f, "acme", start, f.now)

	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL}, "ops"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.m.ContentCaptureFor(ctx, "acme"); ok {
		t.Error("capture turned off: still captures")
	}
	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, ContentCapture: "on"}, "ops"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Delete(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.m.ContentCaptureFor(ctx, "acme"); ok {
		t.Error("policy deleted: still captures")
	}
}

// A run asks on each recording whether its tenant still captures: a policy
// put without capture (or deleted) stops a run that started capturing. While
// it captures, the record's last time keeps up with a long run, in the
// background.
func TestManagerContentCaptureActive_FollowsThePolicyAndKeepsTheRecordCurrent(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{ContentCapture: true}, c)
	ctx := context.Background()
	if f.m.ContentCaptureActive("acme") {
		t.Fatal("no policy: active")
	}
	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, ContentCapture: "on"}, "ops"); err != nil {
		t.Fatal(err)
	}
	start := f.now
	if _, ok := f.m.ContentCaptureFor(ctx, "acme"); !ok {
		t.Fatal("capture on: the run does not capture")
	}
	if !f.m.ContentCaptureActive("acme") {
		t.Fatal("capture on: not active")
	}
	f.now = start.Add(3 * ContentMarkInterval)
	if !f.m.ContentCaptureActive("acme") {
		t.Fatal("capture on: not active later in the run")
	}
	waitRecord(t, f, "acme", start, f.now)

	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL}, "ops"); err != nil {
		t.Fatal(err)
	}
	if f.m.ContentCaptureActive("acme") {
		t.Error("capture turned off: a running capture is still active")
	}
	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, ContentCapture: "on"}, "ops"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Delete(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	if f.m.ContentCaptureActive("acme") {
		t.Error("policy deleted: a running capture is still active")
	}
}

func TestManagerContentCaptureFor_StoredOnUnderAClosedGateExportsTracesWithoutContent(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{}, c)
	ctx := context.Background()
	if err := f.st.TenantTelemetryPolicyPut(ctx, store.TenantTelemetryPolicyRow{TenantID: "acme", Endpoint: c.srv.URL,
		Protocol: "http/protobuf", Signals: []string{SignalTraces}, SamplerRatio: 1, ContentCapture: "on", ContentMaxChars: 2048}); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.router.Tenants(); len(got) != 1 {
		t.Fatalf("destinations = %v: the stored policy's traces should still export", got)
	}
	if _, ok := f.m.ContentCaptureFor(ctx, "acme"); ok {
		t.Error("the operator's gate is off, yet the stored policy captures content")
	}
	if _, err := f.st.TenantTelemetryContentExportGet(ctx, "acme"); err == nil {
		t.Error("a capture was recorded with the gate off")
	}
}

// Content rides on spans: capture is refused for a policy without traces,
// and a stored metrics-only row with capture on exports without it.
func TestManagerPut_ContentCaptureNeedsTheTracesSignal(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{ContentCapture: true}, c)
	ctx := context.Background()
	_, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, Signals: []string{SignalMetrics}, ContentCapture: "on"}, "ops")
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "traces signal") {
		t.Fatalf("metrics only with capture on: err = %v, want a refusal naming the traces signal", err)
	}
	row, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, Signals: []string{SignalTraces, SignalMetrics}, ContentCapture: "on"}, "ops")
	if err != nil || row.ContentCapture != ContentCaptureOn {
		t.Fatalf("traces and metrics with capture on: row = %+v err = %v, want capture on", row, err)
	}

	if err := f.st.TenantTelemetryPolicyPut(ctx, store.TenantTelemetryPolicyRow{TenantID: "beta", Endpoint: c.srv.URL,
		Protocol: "http/protobuf", Signals: []string{SignalMetrics}, SamplerRatio: 1, ContentCapture: "on", ContentMaxChars: 2048}); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.m.ContentCaptureFor(ctx, "beta"); ok {
		t.Error("a stored metrics-only policy captures content")
	}
	if _, err := f.st.TenantTelemetryContentExportGet(ctx, "beta"); err == nil {
		t.Error("a capture was recorded for a policy that exports no spans")
	}
}

// waitRecord waits for tenant's capture record to read first .. last.
func waitRecord(t *testing.T, f *fixture, tenant string, first, last time.Time) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec, err := f.st.TenantTelemetryContentExportGet(context.Background(), tenant)
		if err == nil && rec.LastAt.Equal(last) && rec.FirstAt.Equal(first) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("record = %+v err = %v, want first %v last %v", rec, err, first, last)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// markCountingStore counts the writes of the capture record; each waits for
// release (when set) and fails while fail is set.
type markCountingStore struct {
	teststore.Store
	calls   atomic.Int32
	release chan struct{}
	fail    atomic.Bool
}

func (s *markCountingStore) TenantTelemetryContentExportMark(ctx context.Context, tenant string, at time.Time) error {
	s.calls.Add(1)
	if s.release != nil {
		<-s.release
	}
	if s.fail.Load() {
		return errors.New("store down")
	}
	return s.Store.TenantTelemetryContentExportMark(ctx, tenant, at)
}

// countingManager is a Manager over st whose acme policy captures content.
func countingManager(t *testing.T, st *markCountingStore, c *collector, f *fixture, now func() time.Time) *Manager {
	t.Helper()
	m, err := New(Deps{Config: Config{Enabled: true, MaxRatio: 1, ContentCapture: true}, Store: st,
		Router: f.router, Dial: loopbackDial, TLSConfig: f.tls, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	row, err := m.Check(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, ContentCapture: "on"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Store(ctx, row, "ops"); err != nil {
		t.Fatal(err)
	}
	return m
}

// Run starts that need the record at once share one write of it: a slow store
// is waited on once, not by every run start in a queue of its own.
func TestManagerContentCaptureFor_ConcurrentRunStartsShareOneRecordWrite(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{ContentCapture: true}, c)
	st := &markCountingStore{Store: f.st, release: make(chan struct{})}
	m := countingManager(t, st, c, f, nil)
	const runs = 20
	var wg sync.WaitGroup
	var captured atomic.Int32
	for i := 0; i < runs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok := m.ContentCaptureFor(context.Background(), "acme"); ok {
				captured.Add(1)
			}
		}()
	}
	waitUntil(t, func() bool { return st.calls.Load() >= 1 })
	time.Sleep(50 * time.Millisecond) // a write of each run start's own would be under way by now
	close(st.release)
	wg.Wait()
	if n := st.calls.Load(); n != 1 {
		t.Errorf("%d record writes for %d concurrent run starts, want 1", n, runs)
	}
	if n := captured.Load(); n != runs {
		t.Errorf("%d of %d run starts capture, want every one once the record is written", n, runs)
	}
}

// A record that cannot be written is not retried by every run start: for a
// while after the failure the tenant's runs start without capture, and the
// write is tried again after it.
func TestManagerContentCaptureFor_BacksOffAfterARecordWriteFails(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{ContentCapture: true}, c)
	st := &markCountingStore{Store: f.st}
	st.fail.Store(true)
	now := time.Now().UTC()
	m := countingManager(t, st, c, f, func() time.Time { return now })
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if _, ok := m.ContentCaptureFor(ctx, "acme"); ok {
			t.Fatal("content captured though its export could not be put on record")
		}
	}
	if n := st.calls.Load(); n != 1 {
		t.Errorf("%d record writes in the back-off, want 1", n)
	}
	now = now.Add(ContentMarkRetryAfter)
	st.fail.Store(false)
	if _, ok := m.ContentCaptureFor(ctx, "acme"); !ok {
		t.Error("past the back-off with the store back: the run does not capture")
	}
	if n := st.calls.Load(); n != 2 {
		t.Errorf("%d record writes, want a second once the back-off ran out", n)
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// markFailingStore refuses to record a content capture.
type markFailingStore struct{ teststore.Store }

func (markFailingStore) TenantTelemetryContentExportMark(context.Context, string, time.Time) error {
	return errors.New("store down")
}

func TestManagerContentCaptureFor_ACaptureThatCannotBeRecordedIsRefused(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{ContentCapture: true}, c)
	m, err := New(Deps{Config: Config{Enabled: true, MaxRatio: 1, ContentCapture: true}, Store: markFailingStore{f.st},
		Router: f.router, Dial: loopbackDial, TLSConfig: f.tls})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	row, err := m.Check(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, ContentCapture: "on"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Store(ctx, row, "ops"); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.ContentCaptureFor(ctx, "acme"); ok {
		t.Error("content captured though its export could not be put on record")
	}
}

func TestConfigFromEnv_ContentCaptureIsItsOwnGateUnderTheExportGate(t *testing.T) {
	env := map[string]string{"LOOMCYCLE_TENANT_CONTENT_CAPTURE": "1"}
	get := func(k string) string { return env[k] }
	if cfg, err := ConfigFromEnv(get, nil); err != nil || cfg.ContentCapture {
		t.Fatalf("export gate off: cfg=%+v err=%v, want no capture", cfg, err)
	}
	env["LOOMCYCLE_TENANT_TELEMETRY"] = "1"
	if cfg, err := ConfigFromEnv(get, nil); err != nil || !cfg.ContentCapture {
		t.Fatalf("both gates on: cfg=%+v err=%v", cfg, err)
	}
	delete(env, "LOOMCYCLE_TENANT_CONTENT_CAPTURE")
	if cfg, err := ConfigFromEnv(get, nil); err != nil || cfg.ContentCapture {
		t.Fatalf("capture gate unset: cfg=%+v err=%v, want off by default", cfg, err)
	}
	env["LOOMCYCLE_TENANT_CONTENT_CAPTURE"] = "maybe"
	if _, err := ConfigFromEnv(get, nil); err == nil {
		t.Error("a bad capture gate value passed")
	}
}

// A policy's sampler_ratio thins what its tenant receives, by trace id, and a
// new ratio applies to the spans that end after it is stored.
func TestManagerPut_SamplerRatioThinsWhatTheTenantReceives(t *testing.T) {
	c := newCollector(t)
	f := newFixture(t, Config{}, c)
	ctx := context.Background()
	batch := func() {
		t.Helper()
		for i := 0; i < 20; i++ {
			if err := endOneSpan(f.router, "acme"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, SamplerRatio: ratio(0)}, "ops"); err != nil {
		t.Fatal(err)
	}
	batch()
	if n := c.count(); n != 0 {
		t.Fatalf("ratio 0: the collector got %d spans", n)
	}
	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, SamplerRatio: ratio(1)}, "ops"); err != nil {
		t.Fatal(err)
	}
	batch()
	waitFor(t, func() bool { return c.count() == 20 })
	if _, err := f.put(ctx, "acme", PolicyInput{Endpoint: c.srv.URL, SamplerRatio: ratio(0)}, "ops"); err != nil {
		t.Fatal(err)
	}
	batch()
	if n := c.count(); n != 20 {
		t.Errorf("back to ratio 0: the collector has %d spans, want the 20 sent at ratio 1", n)
	}
}
