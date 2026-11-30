package dto

import "github.com/brienze1/lyrebird/internal/usecase"

// RecorderStatsDTO is the wire shape of the record queue's state, shared by
// GET /__lyrebird/recorder and the recorder_stats MCP tool so the two can
// never drift (constitution Principle II).
type RecorderStatsDTO struct {
	// Queued records are accepted and not yet stored — waiting, or in the
	// batch being written: late, not lost. It can exceed Capacity by one batch.
	Queued   int `json:"queued"`
	Capacity int `json:"capacity"`
	// Bytes is what the queued records hold; MaxBytes bounds it.
	Bytes    int64  `json:"bytes"`
	MaxBytes int64  `json:"max_bytes"`
	Written  uint64 `json:"written"`
	// Retries counts store writes that failed or timed out and were tried
	// again — a slow store shows up here, not as lost records.
	Retries uint64 `json:"retries"`
	// Dropped counts records refused by a full queue.
	Dropped uint64 `json:"dropped"`
	// Discarded counts records the store never accepted within the retry
	// window, or that were still queued at shutdown.
	Discarded uint64 `json:"discarded"`
}

// RecorderStatsToDTO maps the use-case stats onto the wire shape.
func RecorderStatsToDTO(s usecase.RecorderStats) RecorderStatsDTO {
	return RecorderStatsDTO{
		Queued: s.Queued, Capacity: s.Capacity, Bytes: s.Bytes, MaxBytes: s.MaxBytes, Written: s.Written,
		Retries: s.Retries, Dropped: s.Dropped, Discarded: s.Discarded,
	}
}
