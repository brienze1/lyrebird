package httpadmin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/brienze1/lyrebird/internal/adapters/dto"
	"github.com/brienze1/lyrebird/internal/usecase"
)

type fixedRecorderStats usecase.RecorderStats

func (f fixedRecorderStats) Execute(context.Context) usecase.RecorderStats {
	return usecase.RecorderStats(f)
}

func TestRecorderStatsReportsTheQueueAndEveryCounter(t *testing.T) {
	// Arrange
	h := RecorderStats(fixedRecorderStats{Queued: 2, Capacity: 1024, Written: 40, Retries: 3, Dropped: 1, Discarded: 4})
	rec := httptest.NewRecorder()

	// Act
	h(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/__lyrebird/recorder", nil))

	// Assert
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", rec.Code)
	}
	var got dto.RecorderStatsDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := dto.RecorderStatsDTO{Queued: 2, Capacity: 1024, Written: 40, Retries: 3, Dropped: 1, Discarded: 4}
	if got != want {
		t.Fatalf("body %+v, want %+v", got, want)
	}
}
