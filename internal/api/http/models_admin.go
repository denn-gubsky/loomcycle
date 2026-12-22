package http

import (
	"encoding/json"
	"net/http"
)

// modelAliasesResponse is the wire shape for GET /v1/_models: the operator's
// configured model aliases (the top-level `models:` map — RFC AN). A UI (e.g.
// loomboard) reads this to offer aliases in a model picker and STORE the alias
// on an agent/fork instead of a concrete model. Storing the alias means the
// agent tracks the operator's local override of that alias — retarget it once in
// yaml and every agent using it follows, no re-fork — whereas a concrete model
// pins a specific tag that only a new fork can change.
type modelAliasesResponse struct {
	Aliases map[string]modelAliasWire `json:"aliases"`
}

type modelAliasWire struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// Kind is what the alias is tagged for (chat, decision or embedder), so a
	// picker can offer only the aliases that fit. Omitted for an untagged alias,
	// which is a chat model.
	Kind string `json:"kind,omitempty"`
	// Source is the layer that set the alias: yaml, deployment or tenant.
	Source string `json:"source"`
}

// handleListModels returns the configured model aliases (the caller's tenant's). Non-secret
// — provider + model names only, the same shape an operator writes in yaml.
// Tenant-readable: a substrate:tenant operator's UI needs the alias list to
// build a model picker, and sees its own tenant's: the operator's with what
// the stored layers change (RFC IU). json.Marshal emits the map with keys
// sorted, so the output is stable.
func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request) {
	models, err := s.tenantModels(r.Context(), s.adminFocusedTenant(r.Context(), r.URL.Query().Get("tenant")))
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "model_config_unavailable", err.Error())
		return
	}
	resp := modelAliasesResponse{Aliases: make(map[string]modelAliasWire, len(models.Config.Models))}
	for name, ref := range models.Config.Models {
		resp.Aliases[name] = modelAliasWire{Provider: ref.Provider, Model: ref.Model, Kind: ref.Kind, Source: models.Source("models." + name)}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(resp)
}
