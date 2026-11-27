package httpapi

// Per-channel health reporting.

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

// handleChannelHealth returns a JSON summary of segment counts for a channel.
//
// GET /v1/channels/{channelID}/health
func (s *Server) handleChannelHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.manager.Health(chi.URLParam(r, "channelID")))
}
