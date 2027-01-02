package config

import "testing"

// Absent, conversion runs in child processes on every platform (ruling R3 of
// the 2026-11-29 re-grade), at the documented defaults: a parser crash or a
// heap blow-up then kills a child, not the runtime. inprocess is only ever an
// explicit choice.
func TestConversionConfig_AbsentIsLocalAtTheDefaults(t *testing.T) {
	cfg := mustLoadOn(t, transcriptionBase, "")
	got := cfg.Conversion.Resolved()
	want := ConversionConfig{Mode: ConversionLocal, QueueWaitS: 60, QuarantineTTLS: 3600,
		Local: ConversionLocalConfig{Workers: 2, MemoryLimitMB: 1024}}
	if got != want || DefaultConversionMode() != ConversionLocal {
		t.Fatalf("resolved = %+v (default mode %s), want %+v", got, DefaultConversionMode(), want)
	}
}

func TestConversionConfig_LocalKeepsWhatIsWritten(t *testing.T) {
	cfg := mustLoadOn(t, transcriptionBase, "conversion:\n  mode: local\n  queue_wait_s: 5\n  local:\n    workers: 4\n    memory_limit_mb: 512\n")
	got := cfg.Conversion.Resolved()
	if got.Mode != ConversionLocal || got.QueueWaitS != 5 || got.Local.Workers != 4 || got.Local.MemoryLimitMB != 512 || got.QuarantineTTLS != 3600 {
		t.Fatalf("resolved = %+v", got)
	}
}

// Modes a later phase adds, an unknown mode, values out of range and a
// mistyped key are refused at load rather than read as the default.
func TestConversionConfig_RefusesWhatItCannotDo(t *testing.T) {
	refuseTexts(t, transcriptionBase, [][2]string{
		{"conversion:\n  mode: remote\n", "needs the host:port"},
		{"conversion:\n  mode: remote\n  listen: nowhere\n", "not a host:port"},
		{"conversion:\n  mode: local\n  listen: 127.0.0.1:7788\n", "set only in mode"},
		{"conversion:\n  mode: local+remote\n  listen: 0.0.0.0:8787\n", "never a public port"},
		{"conversion:\n  mode: remote\n  listen: 0.0.0.0:7788\n", "set conversion.tls"},
		{"conversion:\n  mode: remote\n  listen: 10.0.0.5:7788\n  tls:\n    cert_file: /c/e.crt\n", "set together"},
		{"conversion:\n  mode: remote\n  listen: 127.0.0.1:7788\n  tls:\n    client_ca_file: /c/ca.crt\n", "needs cert_file"},
		{"conversion:\n  mode: local\n  insecure: true\n", "set only in mode"},
		{"conversion:\n  mode: remote\n  listen: 127.0.0.1:7788\n  tls:\n    cert: x\n", `unknown key "cert"`},
		{"conversion:\n  mode: sideways\n", "unknown mode"},
		{"conversion:\n  mode: local\n  local:\n    workers: 65\n", "outside 1..64"},
		{"conversion:\n  mode: local\n  local:\n    memory_limit_mb: 64\n", "under the 128 MiB"},
		{"conversion:\n  queue_wait_s: -1\n", "may not be negative"},
		{"conversion:\n  mod: local\n", `unknown key "mod"`},
		{"conversion:\n  local:\n    worker: 3\n", `unknown key "worker"`},
	})
}

// A remote mode keeps the worker endpoint it is given.
func TestConversionConfig_RemoteKeepsItsEndpoint(t *testing.T) {
	cfg := mustLoadOn(t, transcriptionBase, "conversion:\n  mode: local+remote\n  listen: 0.0.0.0:7788\n  tls:\n    cert_file: /c/e.crt\n    key_file: /c/e.key\n")
	got := cfg.Conversion.Resolved()
	if got.Listen != "0.0.0.0:7788" || !got.LocalWorkers() || !got.RemoteWorkers() || got.TLS.CertFile != "/c/e.crt" {
		t.Fatalf("resolved = %+v", got)
	}
}

// The worker endpoint is read from worker_endpoint, from the older
// conversion keys, or from both when they agree.
func TestWorkerEndpoint_ResolvesFromEitherBlock(t *testing.T) {
	tlsNew := "worker_endpoint:\n  listen: 10.0.0.5:7788\n  tls:\n    cert_file: /c/e.crt\n    key_file: /c/e.key\n    client_ca_file: /c/ca.crt\n"
	tlsOld := "conversion:\n  mode: remote\n  listen: 10.0.0.5:7788\n  tls:\n    cert_file: /c/e.crt\n    key_file: /c/e.key\n    client_ca_file: /c/ca.crt\n"
	want := WorkerEndpointConfig{Listen: "10.0.0.5:7788", TLS: WorkerEndpointTLSConfig{CertFile: "/c/e.crt", KeyFile: "/c/e.key", ClientCAFile: "/c/ca.crt"}}
	for name, block := range map[string]string{
		"new only":   "conversion:\n  mode: remote\n" + tlsNew,
		"old only":   tlsOld,
		"both equal": tlsOld + tlsNew,
		// Each value from whichever block writes it.
		"split": "conversion:\n  mode: remote\n  tls:\n    client_ca_file: /c/ca.crt\n" +
			"worker_endpoint:\n  listen: 10.0.0.5:7788\n  tls:\n    cert_file: /c/e.crt\n    key_file: /c/e.key\n",
	} {
		cfg := mustLoadOn(t, transcriptionBase, block)
		if got := cfg.ResolvedWorkerEndpoint(); got != want {
			t.Errorf("%s: endpoint = %+v, want %+v", name, got, want)
		}
	}
}

// A value both blocks set differently stops the load, and the message names
// both keys.
func TestWorkerEndpoint_BothBlocksDifferingIsRefused(t *testing.T) {
	refuseEach(t, transcriptionBase, []refusal{
		{"listen", "conversion:\n  mode: remote\n  listen: 127.0.0.1:7788\nworker_endpoint:\n  listen: 127.0.0.1:7789\n", says{"worker_endpoint.listen (\"127.0.0.1:7789\") and conversion.listen", "differ"}},
		{"cert_file", "conversion:\n  mode: remote\n  listen: 10.0.0.5:7788\n  tls:\n    cert_file: /a.crt\n    key_file: /e.key\n" +
			"worker_endpoint:\n  tls:\n    cert_file: /b.crt\n", says{"worker_endpoint.tls.cert_file (\"/b.crt\") and conversion.tls.cert_file", "differ"}},
		{"client_ca_file", "conversion:\n  mode: remote\n  listen: 10.0.0.5:7788\n  tls:\n    cert_file: /e.crt\n    key_file: /e.key\n    client_ca_file: /a.crt\n" +
			"worker_endpoint:\n  tls:\n    client_ca_file: /b.crt\n", says{"worker_endpoint.tls.client_ca_file (\"/b.crt\") and conversion.tls.client_ca_file", "differ"}},
	})
}

// The endpoint's checks apply to the resolved endpoint, whichever block it
// came from, and the message names the block the operator wrote.
func TestWorkerEndpoint_RefusesWhatItCannotServe(t *testing.T) {
	refuseTexts(t, transcriptionBase, [][2]string{
		{"conversion:\n  mode: remote\nworker_endpoint:\n  listen: 0.0.0.0:7788\n", "set worker_endpoint.tls"},
		{"conversion:\n  mode: remote\n  listen: 0.0.0.0:7788\n", "set conversion.tls"},
		{"conversion:\n  mode: remote\nworker_endpoint:\n  listen: nowhere\n", "worker_endpoint.listen: \"nowhere\" is not a host:port"},
		{"conversion:\n  mode: remote\nworker_endpoint:\n  listen: 0.0.0.0:8787\n", "never a public port"},
		{"conversion:\n  mode: remote\nworker_endpoint:\n  listen: 10.0.0.5:7788\n  tls:\n    key_file: /e.key\n", "worker_endpoint.tls: cert_file and key_file"},
		{"conversion:\n  mode: remote\nworker_endpoint:\n  listen: 127.0.0.1:7788\n  tls:\n    client_ca_file: /ca.crt\n", "worker_endpoint.tls.client_ca_file needs"},
		{"conversion:\n  mode: remote\nworker_endpoint:\n  tls:\n    cert_file: /e.crt\n    key_file: /e.key\n", "needs the host:port"},
		{"worker_endpoint:\n  listen: 127.0.0.1:7788\n  tsl: {}\n", `unknown key "tsl"`},
		{"worker_endpoint:\n  listen: 127.0.0.1:7788\n  tls:\n    cert: /e.crt\n", `unknown key "cert"`},
		// Unused in this mode, but still checked.
		{"conversion:\n  mode: inprocess\nworker_endpoint:\n  listen: 0.0.0.0:7788\n", "set worker_endpoint.tls"},
		{"conversion:\n  mode: inprocess\nworker_endpoint:\n  insecure: true\n", "host:port workers attach to is required"},
	})
}

// Plaintext is accepted on the loopback, and off it only when the operator
// says the network is private, in worker_endpoint or the older conversion keys.
func TestWorkerEndpoint_PlaintextNeedsTheLoopbackOrInsecure(t *testing.T) {
	for _, c := range []struct {
		block    string
		insecure bool
	}{
		{"conversion:\n  mode: remote\n  listen: 127.0.0.1:7788\n", false},
		{"conversion:\n  mode: remote\n  listen: 0.0.0.0:7788\n  insecure: true\n", true},
		{"conversion:\n  mode: remote\nworker_endpoint:\n  listen: 0.0.0.0:7788\n  insecure: true\n", true},
		{"conversion:\n  mode: remote\n  insecure: true\nworker_endpoint:\n  listen: 0.0.0.0:7788\n", true},
	} {
		if got := mustLoadOn(t, transcriptionBase, c.block).ResolvedWorkerEndpoint().Insecure; got != c.insecure {
			t.Errorf("%q: insecure = %v, want %v", c.block, got, c.insecure)
		}
	}
}

// worker_endpoint in a mode that attaches no workers of its own loads, with a
// warning that nothing listens on it. workspace.mode remote serves it, so there
// the warning would be false and is not given.
func TestWorkerEndpoint_WarnsOnlyWhenNothingListensOnIt(t *testing.T) {
	const unused = "conversion:\n  mode: inprocess\nworker_endpoint:\n  listen: 127.0.0.1:7788\n"
	if cfg := mustLoadOn(t, transcriptionBase, unused); !warned(cfg, "worker_endpoint is set", "127.0.0.1:7788") {
		t.Errorf("no warning about the unused endpoint in %q", cfg.Warnings)
	}
	if cfg := mustLoadOn(t, transcriptionBase, unused+"workspace:\n  mode: remote\n"); warned(cfg, "worker_endpoint is set") {
		t.Errorf("warned the endpoint workspaces use is unused: %q", cfg.Warnings)
	}
}
