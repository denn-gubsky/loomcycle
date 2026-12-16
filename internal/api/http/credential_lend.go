package http

import (
	"context"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// SetCredentialLends wires RFC IK's lookup of the credentials a parent agent
// lends a child at its start: the names of the parent's agent-scope
// credentials whose lend_to names the child (credential.Engine.LentTo).
// Names only, never a value. Nil ⇒ no child is ever lent anything.
func (s *Server) SetCredentialLends(fn func(ctx context.Context, tenantID, parent, child string) ([]string, error)) {
	s.credLends = fn
}

// childCredentialLend decides what a child is lent at its start (RFC IK):
// nil unless the parent's run was started with no user scope by its
// trigger (a webhook's or a schedule's: CredentialsNoUserScope; a person's
// run whose user scope was only withheld later lends nothing), the parent's own `spawn:` list allows the child (a parent
// with no list lends to no one), and some credential of the parent's names
// it. A team walk's member is started by its team definition, not by the
// parent's Agent tool, and is lent nothing.
//
// The record names the DIRECT parent only and is never inherited: a
// grandchild's is decided here again from its own parent, so a lend reaches
// one level.
//
// A store fault fails the spawn: recording nothing would send a lent name
// to the tenant's credential, under another identity.
func (s *Server) childCredentialLend(ctx context.Context, parent tools.RunIdentityValue, parentPolicy tools.RunPolicy, src nameSource, child string) (*runident.CredentialLend, error) {
	if s.credLends == nil || src == nameFromDefinition || !parent.LendEligible || !parent.CredentialsNoUserScope {
		return nil, nil
	}
	parentName := tools.AgentName(ctx)
	if parentName == "" || parentName == child {
		return nil, nil
	}
	if parentPolicy.Spawn == nil || !config.SpawnAllows(parentPolicy.Spawn, child) {
		return nil, nil
	}
	names, err := s.credLends(ctx, parent.TenantID, parentName, child)
	if err != nil {
		return nil, fmt.Errorf("sub-agent %q: read the credentials %q lends it: %w", child, parentName, err)
	}
	if len(names) == 0 {
		return nil, nil
	}
	return &runident.CredentialLend{Parent: parentName, Child: child, Names: names}, nil
}
