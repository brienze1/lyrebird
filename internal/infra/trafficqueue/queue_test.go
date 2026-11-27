package trafficqueue

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/brienze1/lyrebird/internal/domain"
)

// scriptedStore is an Appender whose every call can be held or failed.
type scriptedStore struct {
	mu      sync.Mutex
	written []string
	calls   int
	// hold, when set, blocks each call until it closes or the call's own
	// context ends — a store whose writer is busy elsewhere.
	hold chan struct{}
	// failFirst fails this many calls before any succeeds.
	failFirst int
	// failAlways fails every call for this record id.
	failAlways string
	// entered is signalled on every call, before it blocks.
	entered chan struct{}
}

func (s *scriptedStore) AppendTraffic(ctx context.Context, t domain.TrafficRecord) error {
	s.mu.Lock()
	s.calls++
	fail := s.calls <= s.failFirst || t.ID == s.failAlways
	hold := s.hold
	s.mu.Unlock()
	if s.entered != nil {
		select {
		case s.entered <- struct{}{}:
		default:
		}
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if fail {
		return errors.New("store: append traffic: database is locked")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.written = append(s.written, t.ID)
	return nil
}

func (s *scriptedStore) ids() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.written...)
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func fast(capacity int) Options {
	return Options{
		Capacity:       capacity,
		AttemptTimeout: 20 * time.Millisecond,
		RetryFor:       5 * time.Second,
		MinBackoff:     time.Millisecond,
		MaxBackoff:     5 * time.Millisecond,
	}
}

func rec(id string) domain.TrafficRecord { return domain.TrafficRecord{ID: id, Partition: "default"} }

func startQueue(t *testing.T, st Appender, opts Options) *Queue {
	t.Helper()
	q := New(st, opts, quiet())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = q.Close(ctx)
	})
	return q
}

func flush(t *testing.T, q *Queue) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := q.Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
}

func TestAWriterSlowerThanEveryAttemptDelaysTheRecordAndLosesNothing(t *testing.T) {
	// Arrange: the store holds every write well past several attempt
	// timeouts before it lets one through.
	st := &scriptedStore{hold: make(chan struct{})}
	q := startQueue(t, st, fast(8))

	// Act: enqueueing returns at once although the store is stuck.
	start := time.Now()
	for _, id := range []string{"r1", "r2", "r3"} {
		if !q.Enqueue(rec(id)) {
			t.Fatalf("enqueue %s refused with room in the queue", id)
		}
	}
	if took := time.Since(start); took > 50*time.Millisecond {
		t.Fatalf("enqueue took %s behind a stuck store", took)
	}
	time.Sleep(10 * fast(8).AttemptTimeout)
	close(st.hold)
	flush(t, q)

	// Assert: every record landed, in order, none dropped or discarded.
	got := st.ids()
	if len(got) != 3 || got[0] != "r1" || got[1] != "r2" || got[2] != "r3" {
		t.Fatalf("written %v, want [r1 r2 r3]", got)
	}
	stats := q.Stats()
	if stats.Dropped != 0 || stats.Discarded != 0 || stats.Written != 3 {
		t.Fatalf("stats %+v, want 3 written and nothing lost", stats)
	}
	if stats.Retries == 0 {
		t.Fatalf("stats %+v: a write outlasting its attempt timeout must be retried", stats)
	}
}

func TestAFailingWriteIsRetriedUntilItLands(t *testing.T) {
	// Arrange
	st := &scriptedStore{failFirst: 4}
	q := startQueue(t, st, fast(8))

	// Act
	q.Enqueue(rec("r1"))
	flush(t, q)

	// Assert
	if got := st.ids(); len(got) != 1 || got[0] != "r1" {
		t.Fatalf("written %v, want [r1]", got)
	}
	if s := q.Stats(); s.Retries != 4 || s.Written != 1 {
		t.Fatalf("stats %+v, want 4 retries then 1 written", s)
	}
}

func TestAFullQueueDropsAndCountsEveryDrop(t *testing.T) {
	// Arrange: the writer holds r1, the queue holds r2; nothing else fits.
	st := &scriptedStore{hold: make(chan struct{}), entered: make(chan struct{}, 1)}
	opts := fast(1)
	opts.AttemptTimeout = time.Minute
	q := startQueue(t, st, opts)
	q.Enqueue(rec("r1"))
	<-st.entered

	// Act
	accepted := 0
	for _, id := range []string{"r2", "r3", "r4"} {
		if q.Enqueue(rec(id)) {
			accepted++
		}
	}

	// Assert
	if accepted != 1 {
		t.Fatalf("accepted %d of 3 with room for 1", accepted)
	}
	if s := q.Stats(); s.Dropped != 2 || s.Queued != 1 || s.Capacity != 1 {
		t.Fatalf("stats %+v, want 2 dropped, 1 queued of 1", s)
	}
	close(st.hold)
	flush(t, q)
	if got := st.ids(); len(got) != 2 {
		t.Fatalf("written %v, want the two accepted records", got)
	}
}

func TestARecordThatNeverLandsIsDiscardedWithoutBlockingTheRest(t *testing.T) {
	// Arrange
	st := &scriptedStore{failAlways: "bad"}
	opts := fast(8)
	opts.RetryFor = 30 * time.Millisecond
	q := startQueue(t, st, opts)

	// Act
	q.Enqueue(rec("bad"))
	q.Enqueue(rec("good"))
	flush(t, q)

	// Assert
	if got := st.ids(); len(got) != 1 || got[0] != "good" {
		t.Fatalf("written %v, want [good]", got)
	}
	if s := q.Stats(); s.Discarded != 1 || s.Dropped != 0 || s.Written != 1 {
		t.Fatalf("stats %+v, want 1 discarded, 1 written", s)
	}
}

func TestFlushWaitsOnlyForWhatWasQueuedBeforeIt(t *testing.T) {
	// Arrange
	st := &scriptedStore{hold: make(chan struct{})}
	q := startQueue(t, st, fast(8))
	q.Enqueue(rec("r1"))

	// Act: a flush cannot finish while r1 is stuck.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := q.Flush(ctx)

	// Assert
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("flush with a stuck record = %v, want deadline exceeded", err)
	}
	close(st.hold)
	flush(t, q)
	if got := st.ids(); len(got) != 1 {
		t.Fatalf("written %v, want [r1]", got)
	}
}

func TestCloseDrainsWhatIsQueuedAndRefusesMore(t *testing.T) {
	// Arrange
	st := &scriptedStore{}
	q := New(st, fast(8), quiet())
	q.Enqueue(rec("r1"))
	q.Enqueue(rec("r2"))

	// Act
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := q.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Assert
	if got := st.ids(); len(got) != 2 {
		t.Fatalf("written %v, want both queued records drained", got)
	}
	if q.Enqueue(rec("late")) {
		t.Fatal("a closed queue accepted a record")
	}
	if s := q.Stats(); s.Dropped != 1 {
		t.Fatalf("stats %+v, want the late record counted as dropped", s)
	}
	if err := q.Close(ctx); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

func TestCloseGivesUpAtItsDeadline(t *testing.T) {
	// Arrange
	st := &scriptedStore{hold: make(chan struct{})}
	opts := fast(8)
	opts.AttemptTimeout = time.Minute
	q := New(st, opts, quiet())
	q.Enqueue(rec("stuck"))

	// Act
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := q.Close(ctx)

	// Assert: Close returns, and the writer has stopped.
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("close = %v, want deadline exceeded", err)
	}
	if s := q.Stats(); s.Discarded != 1 {
		t.Fatalf("stats %+v, want the abandoned record counted as discarded", s)
	}
}

func TestDefaultsApplyToZeroOptions(t *testing.T) {
	q := New(&scriptedStore{}, Options{}, quiet())
	defer func() { _ = q.Close(context.Background()) }()
	if s := q.Stats(); s.Capacity != DefaultCapacity {
		t.Fatalf("capacity %d, want %d", s.Capacity, DefaultCapacity)
	}
}

func TestAQueueOutOfBytesDropsAndCountsLikeAFullOne(t *testing.T) {
	// Arrange: room for many records, but only 100 bytes of them; the
	// writer is stuck so nothing drains.
	st := &scriptedStore{hold: make(chan struct{})}
	opts := fast(8)
	opts.MaxBytes = 100
	opts.AttemptTimeout = time.Minute
	q := startQueue(t, st, opts)
	big := func(id string) domain.TrafficRecord {
		r := rec(id)
		r.Request = make([]byte, 30)
		r.Response = make([]byte, 30)
		return r
	}

	// Act
	first := q.Enqueue(big("r1"))
	second := q.Enqueue(big("r2"))

	// Assert
	if !first || second {
		t.Fatalf("enqueue = %v, %v; want the second 60-byte record refused at a 100-byte budget", first, second)
	}
	if s := q.Stats(); s.Dropped != 1 || s.Bytes != 60 || s.MaxBytes != 100 {
		t.Fatalf("stats %+v, want 1 dropped, 60 of 100 bytes held", s)
	}
	close(st.hold)
	flush(t, q)
	if s := q.Stats(); s.Bytes != 0 {
		t.Fatalf("stats %+v, want the budget released once written", s)
	}
	if !q.Enqueue(big("r3")) {
		t.Fatal("a drained queue refused a record that fits")
	}
}
