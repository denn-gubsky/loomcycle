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
	// CredentialDropped: the request went out without a header, because the
	// credential the header names did not resolve.
	CredentialDropped bool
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
		case status.CredentialDropped:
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

// DiscoveryAdvice says what a reason means and what to do about it. anonymous
// is the server's discovery setting.
func DiscoveryAdvice(reason string, anonymous bool) string {
	switch reason {
	case DiscoveryAuthRejected:
		if anonymous {
			return "the server does not list its tools without sign-in; set discovery: tenant on it"
		}
		return "the server refused to list its tools; discovery signs in with the tenant's stored credential, never a user's or an agent's, so check that one"
	case DiscoveryCredentialUnresolved:
		return "a credential the server's headers name did not resolve for discovery, which uses only the tenant's stored credentials; store it for the tenant"
	case DiscoveryUnreachable:
		return "the server could not be reached, or a network guard refused its address; check that it is up and that its host is allowed"
	case DiscoveryTimeout:
		return "the server did not answer in time"
	case DiscoveryTooLarge:
		return "the server's tool list would put the definition over its size limit, so it was not stored"
	}
	return "the server answered, but initialize or tools/list failed"
}

// discoveryFailure is the report to a run that server's tools could not be
// listed for it. dynamic is a runtime-registered server, whose list
// rediscover can store.
func discoveryFailure(server string, err error, anonymous, dynamic bool) tools.MCPDiscoveryFailure {
	reason := DiscoveryReason(err)
	msg := "the tools of MCP server " + server + " could not be listed at run start (" + reason + "): " + DiscoveryAdvice(reason, anonymous) + ". "
	if dynamic {
		msg += "The next run tries again; mcpserverdef rediscover stores the list."
	} else {
		msg += "The next run tries again."
	}
	return tools.MCPDiscoveryFailure{Tool: ToolName(server, "*"), Message: msg}
}
