package trafficqueue

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/brienze1/lyrebird/internal/domain"
	"github.com/brienze1/lyrebird/internal/usecase"
)

// clearLog records, in order, appends and clears against one store.
type clearLog struct {
	mu     sync.Mutex
	events []string
	hold   chan struct{}
}

func (c *clearLog) add(e string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, e)
}

func (c *clearLog) seen() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.events...)
}

func (c *clearLog) AppendTraffic(ctx context.Context, t domain.TrafficRecord) error {
	if c.hold != nil {
		select {
		case <-c.hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.add("append " + t.ID)
	return nil
}

func (c *clearLog) AppendTrafficBatch(ctx context.Context, ts []domain.TrafficRecord) error {
	if c.hold != nil {
		select {
		case <-c.hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for _, t := range ts {
		c.add("append " + t.ID)
	}
	return nil
}

func (c *clearLog) GetTraffic(context.Context, string, string) (domain.TrafficRecord, error) {
	return domain.TrafficRecord{}, domain.ErrNotFound
}

func (c *clearLog) ListTraffic(context.Context, string, usecase.TrafficFilter) ([]domain.TrafficRecord, error) {
	return nil, nil
}

func (c *clearLog) PruneTraffic(context.Context, time.Time) (int, error) { return 0, nil }

func (c *clearLog) ClearTraffic(_ context.Context, partition string) error {
	c.add("clear " + partition)
	return nil
}

func (c *clearLog) CreatePartition(context.Context, domain.Partition) error { return nil }

func (c *clearLog) GetPartition(context.Context, string) (domain.Partition, error) {
	return domain.Partition{}, nil
}

func (c *clearLog) ListPartitions(context.Context) ([]domain.Partition, error) { return nil, nil }

func (c *clearLog) DeletePartition(_ context.Context, id string) error {
	c.add("delete " + id)
	return nil
}

func TestAClearLandsAfterEveryRecordQueuedBeforeIt(t *testing.T) {
	// Arrange: r1 is queued behind a held store when the clear arrives.
	st := &clearLog{hold: make(chan struct{})}
	q := startQueue(t, st, fast(8))
	q.Enqueue(rec("r1"))
	guarded := q.GuardTraffic(st)
	done := make(chan error, 1)

	// Act
	go func() { done <- guarded.ClearTraffic(context.Background(), "default") }()
	time.Sleep(20 * time.Millisecond)
	close(st.hold)

	// Assert
	if err := <-done; err != nil {
		t.Fatalf("clear: %v", err)
	}
	if got := st.seen(); len(got) != 2 || got[0] != "append r1" || got[1] != "clear default" {
		t.Fatalf("events %v, want [append r1, clear default]", got)
	}
}

func TestADeletedSpaceIsDeletedAfterEveryRecordQueuedBeforeIt(t *testing.T) {
	// Arrange
	st := &clearLog{hold: make(chan struct{})}
	q := startQueue(t, st, fast(8))
	q.Enqueue(rec("r1"))
	guarded := q.GuardPartitions(st)
	done := make(chan error, 1)

	// Act
	go func() { done <- guarded.DeletePartition(context.Background(), "space-a") }()
	time.Sleep(20 * time.Millisecond)
	close(st.hold)

	// Assert
	if err := <-done; err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := st.seen(); len(got) != 2 || got[0] != "append r1" || got[1] != "delete space-a" {
		t.Fatalf("events %v, want [append r1, delete space-a]", got)
	}
}

func TestAClearThatCannotFlushInTimeDoesNotClear(t *testing.T) {
	// Arrange
	st := &clearLog{hold: make(chan struct{})}
	opts := fast(8)
	opts.AttemptTimeout = time.Minute
	q := startQueue(t, st, opts)
	q.Enqueue(rec("r1"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	// Act
	trafficErr := q.GuardTraffic(st).ClearTraffic(ctx, "default")
	partitionErr := q.GuardPartitions(st).DeletePartition(ctx, "space-a")

	// Assert
	if !errors.Is(trafficErr, context.DeadlineExceeded) || !errors.Is(partitionErr, context.DeadlineExceeded) {
		t.Fatalf("errors = %v, %v; want deadline exceeded", trafficErr, partitionErr)
	}
	if got := st.seen(); len(got) != 0 {
		t.Fatalf("events %v, want nothing cleared or deleted", got)
	}
	close(st.hold)
}
