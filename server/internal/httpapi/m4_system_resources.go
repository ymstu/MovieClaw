package httpapi

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/procmetrics"
)

type processResourceSampler interface {
	Sample() (procmetrics.Snapshot, error)
}

func newProcessResourceSampler() processResourceSampler {
	return procmetrics.New()
}

type processResourceView struct {
	CPUPercent  float64 `json:"cpu_percent"`
	MemoryBytes uint64  `json:"memory_bytes"`
	Cores       int     `json:"cores"`
}

func (a *App) registerSystemResourceRoutes(r chi.Router) {
	r.Get("/api/v1/system/resources", a.handleSystemResources)
}

func (a *App) handleSystemResources(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	principal, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, principal) {
		return
	}
	snapshot, err := a.procResources.Sample()
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, processResourceView{
		CPUPercent:  snapshot.CPUPercent,
		MemoryBytes: snapshot.MemoryBytes,
		Cores:       snapshot.Cores,
	}, "success")
}
