package mcp

import (
	"context"
	"errors"
	"net"
	"net/url"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// discovery.go — why an MCP discovery (initialize + tools/list, made to learn
// a server's tools) failed, as a fixed code (RFC IJ). The code and the text
// here are what a run, a definition's author and a client are shown. The error
// itself goes to the operator log only: it can quote the server's URL or its
// answer.

// The reason codes of a failed discovery.
const (
	// DiscoveryAuthRejected: the server answered 401 or 403.
	DiscoveryAuthRejected = "auth_rejected"
	// DiscoveryCredentialUnresolved: a header names a credential that did not
	// resolve, and the server refused the request sent without it.
	DiscoveryCredentialUnresolved = "credential_unresolved"
	// DiscoveryUnreachable: no connection — refused, DNS, the egress guard, or
	// a client that could not be built or spawned.
	DiscoveryUnreachable = "unreachable"
	// DiscoveryTimeout: the handshake ran out of time.
	DiscoveryTimeout = "timeout"
	// DiscoveryProtocolError: the server answered, but initialize or
	// tools/list failed.
	DiscoveryProtocolError = "protocol_error"
	// DiscoveryTooLarge: the tool list would put the definition over its size
	// cap. Only create and fork give it.
	DiscoveryTooLarge = "too_large"
)

// HTTPStatusError is an HTTP server's refusal of an MCP request: the status,
// so a caller need not read it out of the message. Error is the wrapped
// error's text, which may quote the server's answer.
type HTTPStatusError struct {
	Status int
	Err    error
	// Sent are the credentials the request carried. Dropped are those whose
	// header was left out, because they did not resolve.
	Sent, Dropped CredentialKinds
}

// CredentialKinds says where the credentials some headers name come from.
type CredentialKinds struct {
	Stored bool // $cred:, $oauth:, $ghapp:
	PerRun bool // ${run.user_bearer}, ${run.credentials.<name>}
}

// With is k and o together.
func (k CredentialKinds) With(o CredentialKinds) CredentialKinds {
	return CredentialKinds{Stored: k.Stored || o.Stored, PerRun: k.PerRun || o.PerRun}
}

func (e *HTTPStatusError) Error() string { return e.Err.Error() }
func (e *HTTPStatusError) Unwrap() error { return e.Err }

// connectError marks an error from before the server was spoken to: the pool
// could not build, or spawn, its client.
type connectError struct{ error }

func (e connectError) Unwrap() error { return e.error }

// DiscoveryReason is the code of a failed discovery. It reads the error's
// types, never its text.
func DiscoveryReason(err error) string {
	var (
		status *HTTPStatusError
		conn   connectError
		nerr   net.Error
		uerr   *url.Error
	)
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &nerr) && nerr.Timeout():
		return DiscoveryTimeout
	case errors.As(err, &status):
		switch {
		case status.Status != 401 && status.Status != 403:
			return DiscoveryProtocolError
		case status.Dropped != CredentialKinds{}:
			return DiscoveryCredentialUnresolved
		}
		return DiscoveryAuthRejected
	case errors.Is(err, tools.ErrRunCredentialUnavailable):
		// The run's own bearer is a stored credential that did not resolve:
		// nothing was sent.
		return DiscoveryCredentialUnresolved
	case errors.As(err, &conn), errors.As(err, &uerr), nerr != nil, errors.Is(err, context.Canceled):
		return DiscoveryUnreachable
	}
	return DiscoveryProtocolError
}

// DiscoveryAdvice says what a failed discovery's reason (DiscoveryReason)
// means and what to do about it. anonymous is the server's discovery setting.
func DiscoveryAdvice(err error, anonymous bool) string {
	var status *HTTPStatusError
	_ = errors.As(err, &status)
	switch DiscoveryReason(err) {
	case DiscoveryAuthRejected:
		switch sent := status.Sent; {
		case anonymous:
			return "the server does not list its tools without sign-in; set discovery: tenant on it"
		case sent.Stored && sent.PerRun:
			return "the server refused to list its tools; its headers carried the tenant's stored credential and a value the run was started with, so check both"
		case sent.PerRun:
			return "the server refused to list its tools with the value the run was started with (its bearer or one of its credentials), so check that one"
		case sent.Stored:
			return "the server refused to list its tools; discovery signs in with the tenant's stored credential, never a user's or an agent's, so check that one"
		}
		return "the server refused to list its tools, and no header of its definition names a credential"
	case DiscoveryCredentialUnresolved:
		const (
			stored = "a stored credential the server's headers name did not resolve for discovery, which uses only the tenant's; store it for the tenant"
			perRun = "the server's headers name a per-run value (the run's bearer or one of its credentials) that this discovery did not have; only a run started with it can list the tools"
		)
		// With no refusal to read, nothing was sent: the run's own bearer names
		// a stored credential that did not resolve.
		switch {
		case status == nil:
			return "the run's bearer is a stored credential that did not resolve; check that the tenant has it"
		case status.Dropped.Stored && status.Dropped.PerRun:
			return stored + ". Also, " + perRun
		case status.Dropped.PerRun:
			return perRun
		}
		return stored
	case DiscoveryUnreachable:
		return "the server could not be reached, or a network guard refused its address; check that it is up and that its host is allowed"
	case DiscoveryTimeout:
		return "the server did not answer in time"
	}
	return "the server answered, but initialize or tools/list failed"
}

// discoveryFailure is the report to a run that server's tools could not be
// listed for it. dynamic is a runtime-registered server, whose list
// rediscover can store.
func discoveryFailure(server string, err error, anonymous, dynamic bool) tools.MCPDiscoveryFailure {
	msg := "the tools of MCP server " + server + " could not be listed at run start (" + DiscoveryReason(err) + "): " + DiscoveryAdvice(err, anonymous) + ". "
	if dynamic {
		msg += "The next run tries again; mcpserverdef rediscover stores the list."
	} else {
		msg += "The next run tries again."
	}
	return tools.MCPDiscoveryFailure{Tool: ToolName(server, "*"), Message: msg}
}
