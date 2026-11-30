package usecase

import (
	"context"
	"errors"
	"fmt"

	"github.com/brienze1/lyrebird/internal/domain"
)

// ErrRecordQueueFull reports a record dropped because the record queue had
// no room. It is the one way the HTTP data plane loses a record, and every
// occurrence is counted in RecorderStats.Dropped.
var ErrRecordQueueFull = errors.New("record queue full: traffic record dropped")

// TrafficQueue accepts a built record for a background writer. Enqueue
// never blocks; false means the record was dropped (and counted).
type TrafficQueue interface {
	Enqueue(rec domain.TrafficRecord) bool
}

// QueueTraffic records an interaction without making the caller wait on the
// store (FR-002). The record is built here, on the request path, so its ID
// and timestamp are those of the interaction; storing it is the queue's
// job, which retries a slow or failing store instead of losing the record.
// It satisfies the same Execute shape as RecordTraffic, so a data plane can
// take either.
type QueueTraffic struct {
	record *RecordTraffic
	queue  TrafficQueue
}

// NewQueueTraffic builds a QueueTraffic use case.
func NewQueueTraffic(record *RecordTraffic, queue TrafficQueue) *QueueTraffic {
	return &QueueTraffic{record: record, queue: queue}
}

// Execute builds the record and queues it. It returns ErrRecordQueueFull
// when the queue had no room; the record is then lost, and counted.
func (uc *QueueTraffic) Execute(_ context.Context, in RecordTrafficInput) (domain.TrafficRecord, error) {
	rec, err := uc.record.Build(in)
	if err != nil {
		return domain.TrafficRecord{}, err
	}
	if !uc.queue.Enqueue(rec) {
		return rec, fmt.Errorf("usecase: record %s %s: %w", in.Method, in.Path, ErrRecordQueueFull)
	}
	return rec, nil
}

// RecorderStats is the record queue's state: how deep it is now, and what
// it has done since start. Dropped counts records refused by a full queue;
// Discarded counts records the store never accepted within the retry
// window, or that were still queued at shutdown. Queued counts every record
// accepted and not yet stored, the batch being written included; Queued > 0
// means records are late, not lost.
type RecorderStats struct {
	Queued    int
	Capacity  int
	Bytes     int64
	MaxBytes  int64
	Written   uint64
	Retries   uint64
	Dropped   uint64
	Discarded uint64
}

// RecorderStatsSource reports the record queue's state.
type RecorderStatsSource interface {
	Stats() RecorderStats
}

// GetRecorderStats reports the record queue's state, so a reader of the
// traffic log can tell a late record from a lost one.
type GetRecorderStats struct{ source RecorderStatsSource }

// NewGetRecorderStats builds a GetRecorderStats use case.
func NewGetRecorderStats(source RecorderStatsSource) *GetRecorderStats {
	return &GetRecorderStats{source: source}
}

// Execute returns the current stats.
func (uc *GetRecorderStats) Execute(_ context.Context) RecorderStats {
	return uc.source.Stats()
}
