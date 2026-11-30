package trafficqueue

import (
	"context"
	"fmt"

	"github.com/brienze1/lyrebird/internal/usecase"
)

// GuardTraffic wraps repo so a clear first waits for every record queued
// before it. Without this, a record served before a reset or clear_traffic
// could land after it and leak into whatever the caller does next.
func (q *Queue) GuardTraffic(repo usecase.TrafficRepo) usecase.TrafficRepo {
	return flushedTraffic{TrafficRepo: repo, q: q}
}

// GuardPartitions wraps repo so deleting a space first waits for every
// record queued before it, for the same reason: a late record must not
// recreate traffic in a space that was just deleted.
func (q *Queue) GuardPartitions(repo usecase.PartitionRepo) usecase.PartitionRepo {
	return flushedPartitions{PartitionRepo: repo, q: q}
}

type flushedTraffic struct {
	usecase.TrafficRepo
	q *Queue
}

func (r flushedTraffic) ClearTraffic(ctx context.Context, partition string) error {
	if err := r.q.Flush(ctx); err != nil {
		return fmt.Errorf("trafficqueue: flush before clear: %w", err)
	}
	return r.TrafficRepo.ClearTraffic(ctx, partition)
}

type flushedPartitions struct {
	usecase.PartitionRepo
	q *Queue
}

func (r flushedPartitions) DeletePartition(ctx context.Context, id string) error {
	if err := r.q.Flush(ctx); err != nil {
		return fmt.Errorf("trafficqueue: flush before delete: %w", err)
	}
	return r.PartitionRepo.DeletePartition(ctx, id)
}
