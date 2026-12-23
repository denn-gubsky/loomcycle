package http

import "github.com/denn-gubsky/loomcycle/internal/modelconfig"

// ModelConfig is the manager of the model configuration changed while the
// service runs (RFC IU), nil without a store.
func (s *Server) ModelConfig() *modelconfig.Manager { return s.modelConfig }
