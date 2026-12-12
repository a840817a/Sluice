package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/errkind"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// AdminServer holds dependencies for admin API handlers.
type AdminServer struct {
	manager *ch.Manager
	ctx     context.Context // parent context for starting channels
}

// NewAdminServer creates an AdminServer.
func NewAdminServer(ctx context.Context, manager *ch.Manager) *AdminServer {
	return &AdminServer{manager: manager, ctx: ctx}
}

// handleListChannels returns all configured channels with their running status.
//
// GET /admin/api/channels
func (a *AdminServer) handleListChannels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.manager.Channels())
}

// createRequest is the body of POST /admin/api/channels: a Channel's Config,
// and the id it is to have (empty: the gateway picks one).
type createRequest struct {
	ID string `json:"id"`
	ch.Config
}

// addKeysRequest is the body of POST /admin/api/channels/{channelID}/keys:
// the content keys to add, as the channel's key syntax spells them.
type addKeysRequest struct {
	ContentKeys []string `json:"content_keys"`
}

// handleCreateChannel creates and starts a new channel.
//
// POST /admin/api/channels
func (a *AdminServer) handleCreateChannel(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, errkind.New(errkind.Invalid, "invalid_request", "invalid JSON: "+err.Error()))
		return
	}
	if req.ID == "" {
		req.ID = uuid.New().String()
	}
	if err := a.manager.Create(a.ctx, req.ID, req.Config); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, createResponse{ID: req.ID, Title: req.Config.Title})
}

// createResponse is the answer to creating a channel: the ID it was given (the
// one the server made up, when the request had none) and its title.
type createResponse struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// keysAddedResponse is the answer to adding content keys: the KIDs that were
// added, never the key values.
type keysAddedResponse struct {
	AddedKIDs []string `json:"added_kids"`
}

// modeResponse is the answer to a request that changes a channel's mode or
// takes it offline: the channel and the mode it is in, or is on its way to,
// as the status API names it, or "stopped" when the operator stopped it.
type modeResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// updateResponse tells the caller whether the edit interrupted the channel, so
// the admin UI can report what actually happened rather than always claiming a
// restart.
type updateResponse struct {
	ID        string `json:"id"`
	Restarted bool   `json:"restarted"`
	// RestartFields lists the edited fields that forced the restart. Empty when
	// nothing was restarted, and when the channel simply was not running.
	RestartFields []string `json:"restart_fields,omitempty"`
}

// handleUpdateChannel replaces the config for an existing channel.
//
// Most edits are applied to the running channel in place. Only fields that Start
// freezes into long-lived state (see channel.restartRequired) force a stop and
// start, because restarting re-scans segments from disk and resets the HLS media
// sequence. A channel the operator stopped stays stopped: the edit is stored
// and nothing starts.
//
// PUT /admin/api/channels/{channelID}
func (a *AdminServer) handleUpdateChannel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "channelID")
	var cfg ch.Config
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		// An unknown channel is a 404 whatever the body says. A body that
		// decodes reaches UpdateConfig, which looks the channel up before
		// judging it; one that does not is judged here.
		if _, ok := a.manager.Channel(id); !ok {
			writeError(w, ch.ErrChannelNotFound)
			return
		}
		writeError(w, errkind.New(errkind.Invalid, "invalid_request", "invalid JSON: "+err.Error()))
		return
	}
	result, err := a.manager.UpdateConfig(a.ctx, id, cfg)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updateResponse{
		ID: id, Restarted: result.Restarted,
		RestartFields: result.RestartFields,
	})
}

// handleAddKeys adds content keys to a DASH decrypt channel. It is all or
// nothing: a KID the channel already holds is a 409 and nothing is stored.
// The response names KIDs, never key values.
//
// POST /admin/api/channels/{channelID}/keys
func (a *AdminServer) handleAddKeys(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "channelID")
	var req addKeysRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, errkind.New(errkind.Invalid, "invalid_request", "invalid JSON: "+err.Error()))
		return
	}
	added, err := a.manager.AddContentKeys(a.ctx, id, req.ContentKeys)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, keysAddedResponse{AddedKIDs: added})
}

// handleRestartChannel stops and starts a channel with its stored config,
// without changing anything. It gives an operator a way to force the re-scan
// and reconnect that an edit no longer performs on its own. On a stopped
// channel it is how the channel starts, and it stores that the channel is to
// run.
//
// POST /admin/api/channels/{channelID}/restart
func (a *AdminServer) handleRestartChannel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "channelID")
	if err := a.manager.Restart(a.ctx, id); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updateResponse{ID: id, Restarted: true})
}

// handleStopChannel takes a running channel offline: its runtime ends, its
// settings and data stay, and the store says it is not to run, so it stays
// down across a gateway restart until the restart action starts it.
//
// POST /admin/api/channels/{channelID}/stop
func (a *AdminServer) handleStopChannel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "channelID")
	if err := a.manager.StopChannel(id); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, modeResponse{ID: id, Status: stoppedStatus})
}

// stoppedStatus is the Status of the answer to a stop. It is not a channel
// mode: a stopped channel has none.
const stoppedStatus = "stopped"

// handleDeleteChannel removes a channel. Its data stays on disk unless
// purge=true asks for it to be removed too; Exports are kept either way.
//
// DELETE /admin/api/channels/{channelID}?purge=true
func (a *AdminServer) handleDeleteChannel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "channelID")
	var opts ch.DeleteOptions
	if v := r.URL.Query().Get("purge"); v != "" {
		purge, err := strconv.ParseBool(v)
		if err != nil {
			writeError(w, errkind.New(errkind.Invalid, "invalid_request", "purge must be true or false"))
			return
		}
		opts.PurgeData = purge
	}
	if err := a.manager.Delete(id, opts); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleChannelStatus returns real-time stats for one channel.
//
// GET /admin/api/channels/{channelID}/status
func (a *AdminServer) handleChannelStatus(w http.ResponseWriter, r *http.Request) {
	info, ok := a.manager.Channel(chi.URLParam(r, "channelID"))
	if !ok {
		writeError(w, ch.ErrChannelNotFound)
		return
	}
	writeJSON(w, http.StatusOK, info.Status)
}

// handleTransitionToVOD manually triggers a live→VOD transition for a channel.
// Used when the origin does not emit a type=static MPD signal.
//
// POST /admin/api/channels/{channelID}/transition-to-vod
func (a *AdminServer) handleTransitionToVOD(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "channelID")
	if err := a.manager.TransitionToVOD(id); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, modeResponse{ID: id, Status: ch.ModeTransitioning.String()})
}

// handleRestoreToLive brings a VOD channel back to live ingest, undoing an
// automatic transition that fired on an origin hiccup.
//
// POST /admin/api/channels/{channelID}/restore-to-live
func (a *AdminServer) handleRestoreToLive(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "channelID")
	// a.ctx, never the request's: the channel outlives the response, and a
	// request-scoped context would cancel its ingest the moment this returns.
	if err := a.manager.RestoreToLive(a.ctx, id); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, modeResponse{ID: id, Status: ch.ModeLive.String()})
}

// --- helpers ---

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
