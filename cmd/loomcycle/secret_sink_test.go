package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/logging"
	"github.com/denn-gubsky/loomcycle/internal/redact"
)

// TestSecretSink_EveryRegisteredValueIsMaskedInLogLines: a secret resolved at
// run time ($cred:, a minted token, a provider key the operator plane
// obtained, the credential part of a fetched URL) went to the server's
// redactor only, so an error that carried it was logged in clear (E-5). Each
// registration also reaches the log redactor.
func TestSecretSink_EveryRegisteredValueIsMaskedInLogLines(t *testing.T) {
	logs := redact.New(nil, false)
	var out bytes.Buffer
	logger := logging.New(logging.Options{Out: &out, Redactor: logs})

	server := redact.New(nil, false)
	sink := &secretSink{logs: logs}
	sink.set(func() *redact.Redactor { return server })

	ctx := context.Background()
	values := map[string]func(string){
		"operator":   sink.register,
		"credential": func(v string) { sink.registerCredential(ctx, "t1", v) },
		"observed":   func(v string) { sink.registerObserved(ctx, v) },
	}
	for kind, register := range values {
		secret := "s3cr3t-" + kind + "-value-0123456789"
		register(secret)
		out.Reset()
		logger.Error("upstream call failed", "err", errors.New("GET https://api.example/?key="+secret+": 401"))
		if strings.Contains(out.String(), secret) {
			t.Errorf("%s: the log line holds the registered value: %s", kind, out.String())
		}
		if !strings.Contains(out.String(), "[redacted") {
			t.Errorf("%s: the log line has no redaction marker: %s", kind, out.String())
		}
		if got := server.String(secret); strings.Contains(got, secret) {
			t.Errorf("%s: the server redactor no longer masks it: %q", kind, got)
		}
	}
}

// TestSecretSink_NoLogRedactorIsANoOp: a sink built without a log redactor
// (tests, subcommands) still forwards to the server's.
func TestSecretSink_NoLogRedactorIsANoOp(t *testing.T) {
	server := redact.New(nil, false)
	sink := &secretSink{}
	sink.set(func() *redact.Redactor { return server })
	sink.register("operator-secret-0123456789")
	if got := server.String("operator-secret-0123456789"); strings.Contains(got, "operator-secret") {
		t.Errorf("server redactor did not mask: %q", got)
	}
}
