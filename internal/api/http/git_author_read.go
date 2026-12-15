package http

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/useraddr"
)

// gitAuthorPolicy is the deployment's git.author naming policy, resolved;
// the defaults when no config is loaded.
func (s *Server) gitAuthorPolicy() (config.GitAuthorConfig, useraddr.Policy) {
	var c config.GitAuthorConfig
	if cfg := s.cfg(); cfg != nil {
		c = cfg.Git.Author
	}
	c = c.Resolved()
	return c, builtin.GitAuthorPolicy(c, s.deploymentLabel)
}

// SetDeploymentLabel shares the shared tenant's label holder (RFC IF Q3a)
// the Git tool holds, so the user read, /v1/_me and the OIDC fallback email
// name the address a commit uses; a restore that adopts a deployment id
// updates it through this server.
func (s *Server) SetDeploymentLabel(d *useraddr.DeploymentLabel) { s.deploymentLabel = d }

// gitAuthorOf is who a commit made for (tenant, subject) names as its author
// (RFC IF Q5), computed as the commit computes it; nil unless git.author is
// in mode user, where no commit names the person.
func (s *Server) gitAuthorOf(ctx context.Context, tenant, subject string) *useraddr.Author {
	c, p := s.gitAuthorPolicy()
	if c.Mode != config.GitAuthorModeUser || subject == "" {
		return nil
	}
	var dir useraddr.Directory
	if s.store != nil {
		dir = s.store
	}
	a := p.Author(ctx, dir, tenant, subject)
	return &a
}
