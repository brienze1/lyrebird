package httpadmin

import (
	"context"
	"net/http"

	"github.com/brienze1/lyrebird/internal/adapters/dto"
	"github.com/brienze1/lyrebird/internal/usecase"
)

type recorderStatsUseCase interface {
	Execute(ctx context.Context) usecase.RecorderStats
}

// RecorderStats handles GET /__lyrebird/recorder (contracts/admin-rest.md):
// the record queue's depth and counters, so a reader of the traffic log can
// tell a record that is late (queued) from one that was lost (dropped or
// discarded).
func RecorderStats(uc recorderStatsUseCase) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, dto.RecorderStatsToDTO(uc.Execute(r.Context())))
	}
}
