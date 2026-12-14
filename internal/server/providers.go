package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
)

// adminProviders lists the configured model providers: type, address and
// the models configured for each. API keys are never shown.
func (s *Server) adminProviders(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.Models.Providers())
}

// adminProviderModels asks one configured provider which models it serves,
// to help write the models section of the configuration. Only the
// provider's configured address is contacted.
func (s *Server) adminProviderModels(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	known := false
	for _, p := range s.Models.Providers() {
		known = known || p.Name == name
	}
	if !known {
		writeErr(w, 404, "no such provider")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	ids, err := s.Models.ListModels(ctx, name)
	switch {
	case errors.Is(err, registry.ErrNoListing):
		writeErr(w, 400, err.Error())
		return
	case err != nil:
		msg := "the provider did not answer"
		var ae *llm.APIError
		if errors.As(err, &ae) && ae.StatusCode != 0 {
			msg = "the provider answered HTTP " + http.StatusText(ae.StatusCode)
		}
		s.audit(r, "provider.list_models", name, map[string]any{"ok": false})
		writeErr(w, 502, msg)
		return
	}
	s.audit(r, "provider.list_models", name, map[string]any{"ok": true, "count": len(ids)})
	writeJSON(w, 200, map[string]any{"provider": name, "models": ids})
}
