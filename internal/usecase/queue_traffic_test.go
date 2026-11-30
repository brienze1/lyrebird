package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/brienze1/lyrebird/internal/domain"
)

// fakeQueue is a TrafficQueue with room for a fixed number of records.
type fakeQueue struct {
	room     int
	accepted []domain.TrafficRecord
}

func (q *fakeQueue) Enqueue(rec domain.TrafficRecord) bool {
	if len(q.accepted) >= q.room {
		return false
	}
	q.accepted = append(q.accepted, rec)
	return true
}

func (q *fakeQueue) Stats() RecorderStats {
	return RecorderStats{Queued: len(q.accepted), Capacity: q.room}
}

func queueTrafficFor(q *fakeQueue, at time.Time) (*QueueTraffic, *fakeTrafficRepo) {
	repo := &fakeTrafficRepo{}
	return NewQueueTraffic(NewRecordTraffic(repo, fixedClock{t: at}, &sequentialIDs{}), q), repo
}

func TestQueueTrafficQueuesTheBuiltRecordWithoutTouchingTheStore(t *testing.T) {
	// Arrange
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	q := &fakeQueue{room: 1}
	uc, repo := queueTrafficFor(q, at)

	// Act
	got, err := uc.Execute(context.Background(), RecordTrafficInput{
		Partition: "default", Method: "POST", Host: "stac", Path: "/search", Status: 200,
		RequestBody: []byte(`{"datetime":"x"}`),
	})

	// Assert
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(q.accepted) != 1 || q.accepted[0].ID != got.ID {
		t.Fatalf("queued %+v, want the returned record", q.accepted)
	}
	if !got.Timestamp.Equal(at) || got.Path != "/search" || got.ID == "" {
		t.Fatalf("record %+v: want the interaction's own id, path and timestamp", got)
	}
	if len(repo.appended) != 0 {
		t.Fatalf("the store was written synchronously: %+v", repo.appended)
	}
}

func TestQueueTrafficReportsAFullQueue(t *testing.T) {
	// Arrange
	uc, _ := queueTrafficFor(&fakeQueue{room: 0}, time.Now())

	// Act
	_, err := uc.Execute(context.Background(), RecordTrafficInput{Partition: "default", Method: "GET", Path: "/x"})

	// Assert
	if !errors.Is(err, ErrRecordQueueFull) {
		t.Fatalf("Execute on a full queue = %v, want ErrRecordQueueFull", err)
	}
}

func TestGetRecorderStatsReportsTheSource(t *testing.T) {
	// Arrange
	uc := NewGetRecorderStats(&fakeQueue{room: 7})

	// Act
	got := uc.Execute(context.Background())

	// Assert
	if got.Capacity != 7 {
		t.Fatalf("stats %+v, want capacity 7", got)
	}
}
