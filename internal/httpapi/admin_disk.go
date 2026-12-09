package httpapi

import (
	"net/http"

	ch "github.com/a840817a/sluice/internal/channel"
)

// diskResponse is the answer of GET /admin/api/disk. FreeBytes and TotalBytes
// are left out when the filesystem's space is unknown.
type diskResponse struct {
	FreeBytes  *uint64        `json:"free_bytes,omitempty"`
	TotalBytes *uint64        `json:"total_bytes,omitempty"`
	UsedBytes  int64          `json:"used_bytes"`
	Leftovers  []diskLeftover `json:"leftovers"`
	// LowSpace says where the free space stands against the low-space levels.
	LowSpace ch.LowSpaceStatus `json:"low_space"`
	// HistoryDefault is the gateway's store history block as written: what a
	// channel with no history of its own inherits.
	HistoryDefault historyDefault `json:"history_default"`
	// Cleanup is the gateway's store.cleanup, disabled or on_expire: whether a
	// channel under history window deletes what falls out of its window.
	Cleanup string `json:"cleanup"`
}

// historyDefault is store.history and its limits, as the config spells them.
type historyDefault struct {
	History         string `json:"history"`
	HistoryMaxAge   string `json:"history_max_age"`
	HistoryMaxBytes string `json:"history_max_bytes"`
}

// diskLeftover is a directory of the data dir that belongs to no configured
// channel.
type diskLeftover struct {
	Name        string `json:"name"`
	DataBytes   int64  `json:"data_bytes"`
	ExportBytes int64  `json:"export_bytes"`
}

// handleDisk reports the filesystem's space and what the data dir's
// directories hold.
//
// GET /admin/api/disk
func (a *AdminServer) handleDisk(w http.ResponseWriter, r *http.Request) {
	rep := a.manager.DiskUsage()
	out := diskResponse{
		FreeBytes: rep.Free, TotalBytes: rep.Total, UsedBytes: rep.Used,
		Leftovers: make([]diskLeftover, 0, len(rep.Leftovers)),
		LowSpace:  a.manager.LowSpace(),
	}
	h := a.manager.HistoryDefault()
	out.HistoryDefault = historyDefault{History: string(h.History), HistoryMaxAge: h.MaxAge, HistoryMaxBytes: h.MaxBytes}
	out.Cleanup = string(a.manager.Cleanup())
	for _, l := range rep.Leftovers {
		out.Leftovers = append(out.Leftovers, diskLeftover{Name: l.Name, DataBytes: l.Data, ExportBytes: l.Export})
	}
	writeJSON(w, http.StatusOK, out)
}
