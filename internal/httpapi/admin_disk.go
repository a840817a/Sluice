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
	for _, l := range rep.Leftovers {
		out.Leftovers = append(out.Leftovers, diskLeftover{Name: l.Name, DataBytes: l.Data, ExportBytes: l.Export})
	}
	writeJSON(w, http.StatusOK, out)
}
