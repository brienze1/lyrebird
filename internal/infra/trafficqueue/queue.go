// Package trafficqueue moves traffic recording off the response path.
//
// Every data plane used to append its record synchronously, after the
// response but before the handler returned, through the store's single
// serialized SQLite writer under a hard 5 s deadline. A busy writer cost
// both sides: the client waited for the deadline, and on timeout the record
// was dropped with nothing but a log line — so a request that had been
// served read, from the traffic log, as one that never happened.
//
// Queue is a bounded FIFO drained by one writer goroutine. Enqueue never
// blocks; the writer retries a failed or timed-out append with backoff, so
// a slow store delays a record instead of losing it. Two things lose a
// record, and both are counted: a full queue (Dropped) and a record that
// still has not landed after Options.RetryFor, or is abandoned at shutdown
// (Discarded). One writer keeps records in the order they were served.
//
// The writer takes everything waiting, up to Options.BatchRecords records
// and Options.BatchBytes bytes, and writes it in one store transaction. A
// store that pays per commit (fsync, or a turn on a shared connection)
// then pays once per batch, not once per record.
package trafficqueue

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/brienze1/lyrebird/internal/domain"
	"github.com/brienze1/lyrebird/internal/usecase"
)

// Defaults for a zero Options field.
const (
	DefaultCapacity       = 1024
	DefaultMaxBytes       = 256 << 20
	DefaultAttemptTimeout = 30 * time.Second
	DefaultRetryFor       = 2 * time.Minute
	DefaultMinBackoff     = 50 * time.Millisecond
	DefaultMaxBackoff     = 2 * time.Second
	DefaultBatchRecords   = 256
	DefaultBatchBytes     = 32 << 20
)

// Appender is the store write the queue drains into. Appending the same
// record twice must be harmless: an attempt that timed out may still have
// committed, and the retry carries the same record ID.
//
// AppendTrafficBatch writes every record or none of them, in one
// transaction. AppendTraffic writes one; the queue falls back to it to find
// the record a batch keeps failing on, so that record alone is discarded.
type Appender interface {
	AppendTraffic(ctx context.Context, t domain.TrafficRecord) error
	AppendTrafficBatch(ctx context.Context, ts []domain.TrafficRecord) error
}

// Options tunes a Queue. Zero fields take the defaults above.
type Options struct {
	// Capacity is how many records may wait for the store at once.
	Capacity int
	// MaxBytes bounds the request and response bytes those records hold
	// together. Each record carries bodies up to the body cap, so a count
	// alone does not bound memory: 1024 records at an 8 MiB cap is 16 GiB.
	MaxBytes int64
	// AttemptTimeout bounds one append. It only frees the writer to retry;
	// a timed-out record is never given up on for that alone.
	AttemptTimeout time.Duration
	// RetryFor is how long one record is retried before it is discarded —
	// the bound that stops a record the store will never accept from
	// blocking every record behind it.
	RetryFor time.Duration
	// MinBackoff and MaxBackoff bound the exponential wait between attempts.
	MinBackoff, MaxBackoff time.Duration
	// BatchRecords and BatchBytes bound one store transaction. A record
	// larger than BatchBytes is written in a batch of its own.
	BatchRecords int
	BatchBytes   int64
}

func (o Options) withDefaults() Options {
	if o.Capacity <= 0 {
		o.Capacity = DefaultCapacity
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMaxBytes
	}
	if o.AttemptTimeout <= 0 {
		o.AttemptTimeout = DefaultAttemptTimeout
	}
	if o.RetryFor <= 0 {
		o.RetryFor = DefaultRetryFor
	}
	if o.MinBackoff <= 0 {
		o.MinBackoff = DefaultMinBackoff
	}
	if o.MaxBackoff < o.MinBackoff {
		o.MaxBackoff = max(DefaultMaxBackoff, o.MinBackoff)
	}
	if o.BatchRecords <= 0 {
		o.BatchRecords = DefaultBatchRecords
	}
	if o.BatchBytes <= 0 {
		o.BatchBytes = DefaultBatchBytes
	}
	return o
}

// Queue is the bounded record queue and its writer.
type Queue struct {
	store Appender
	opts  Options
	log   *slog.Logger

	// mu makes "accept and count" one step, so accepted is exactly the
	// number of records ahead of any later Flush, in channel order.
	mu       sync.Mutex
	closed   bool
	accepted uint64
	records  chan domain.TrafficRecord
	// bytes is what the records accepted but not yet processed hold, the
	// batch the writer is on included.
	bytes int64

	processed atomic.Uint64
	written   atomic.Uint64
	retries   atomic.Uint64
	dropped   atomic.Uint64
	discarded atomic.Uint64

	// progress is closed and replaced each time a record is processed, so
	// Flush can wait without polling.
	progressMu sync.Mutex
	progress   chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

// New starts a Queue writing into store.
func New(store Appender, opts Options, log *slog.Logger) *Queue {
	opts = opts.withDefaults()
	ctx, cancel := context.WithCancel(context.Background())
	q := &Queue{
		store:    store,
		opts:     opts,
		log:      log,
		records:  make(chan domain.TrafficRecord, opts.Capacity),
		progress: make(chan struct{}),
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
	}
	go q.run()
	return q
}

// Enqueue hands rec to the writer without waiting. It reports false, and
// counts the drop, when the queue is closed or full — out of records, or
// out of bytes.
func (q *Queue) Enqueue(rec domain.TrafficRecord) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	size := recordBytes(rec)
	if q.closed || q.bytes+size > q.opts.MaxBytes {
		q.dropped.Add(1)
		return false
	}
	select {
	case q.records <- rec:
		q.accepted++
		q.bytes += size
		return true
	default:
		q.dropped.Add(1)
		return false
	}
}

// Flush waits until every record accepted before the call has been written
// or discarded. Clearing traffic flushes first, so a record served before
// the clear cannot land after it.
func (q *Queue) Flush(ctx context.Context) error {
	q.mu.Lock()
	target := q.accepted
	q.mu.Unlock()
	for {
		q.progressMu.Lock()
		wait := q.progress
		q.progressMu.Unlock()
		if q.processed.Load() >= target {
			return nil
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Stats reports the queue's depth and lifetime counters. Queued is every
// record accepted and not yet written or discarded — the batch the writer
// holds included, so it can exceed Capacity by up to one batch. A record
// the writer has taken but not committed is still late, and a reader
// waiting for Queued == 0 must wait for it too.
func (q *Queue) Stats() usecase.RecorderStats {
	queued, bytes := q.pending()
	return usecase.RecorderStats{
		Queued:    queued,
		Capacity:  q.opts.Capacity,
		Bytes:     bytes,
		MaxBytes:  q.opts.MaxBytes,
		Written:   q.written.Load(),
		Retries:   q.retries.Load(),
		Dropped:   q.dropped.Load(),
		Discarded: q.discarded.Load(),
	}
}

func (q *Queue) pending() (int, int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return int(q.accepted - q.processed.Load()), q.bytes
}

// recordBytes is what a queued record holds in memory: its encoded request
// and response, bodies included.
func recordBytes(rec domain.TrafficRecord) int64 {
	return int64(len(rec.Request) + len(rec.Response))
}

// Close stops accepting records and drains what is queued. If ctx ends
// first, the writer abandons what is left (counted as discarded) and Close
// returns ctx's error once it has stopped. Close is idempotent.
func (q *Queue) Close(ctx context.Context) error {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.records)
	}
	q.mu.Unlock()
	select {
	case <-q.done:
		return nil
	case <-ctx.Done():
		q.cancel()
		<-q.done
		return ctx.Err()
	}
}

func (q *Queue) run() {
	defer close(q.done)
	defer q.cancel()
	for {
		batch, ok := q.nextBatch()
		if !ok {
			return
		}
		q.writeBatch(batch)
		var size int64
		for _, rec := range batch {
			size += recordBytes(rec)
		}
		// processed and bytes move together under mu, so Stats never shows a
		// record as both written and still queued.
		q.mu.Lock()
		q.bytes -= size
		q.processed.Add(uint64(len(batch)))
		q.mu.Unlock()
		q.progressMu.Lock()
		close(q.progress)
		q.progress = make(chan struct{})
		q.progressMu.Unlock()
	}
}

// nextBatch waits for one record, then takes whatever else is already
// waiting, up to the batch bounds. It reports false once the queue is closed
// and empty.
func (q *Queue) nextBatch() ([]domain.TrafficRecord, bool) {
	first, ok := <-q.records
	if !ok {
		return nil, false
	}
	batch := []domain.TrafficRecord{first}
	size := recordBytes(first)
	for len(batch) < q.opts.BatchRecords {
		select {
		case rec, ok := <-q.records:
			if !ok {
				return batch, true
			}
			batch = append(batch, rec)
			size += recordBytes(rec)
			if size >= q.opts.BatchBytes {
				return batch, true
			}
		default:
			return batch, true
		}
	}
	return batch, true
}

// writeBatch appends batch in one transaction, retrying until it lands,
// RetryFor runs out, or the queue is shut down. A batch that still fails at
// the end of its window is written one record at a time, each tried once,
// so a record the store will never take is discarded alone rather than
// taking its whole batch with it.
func (q *Queue) writeBatch(batch []domain.TrafficRecord) {
	err := q.retry(func(ctx context.Context) error {
		if len(batch) == 1 {
			return q.store.AppendTraffic(ctx, batch[0])
		}
		return q.store.AppendTrafficBatch(ctx, batch)
	})
	switch {
	case err == nil:
		q.written.Add(uint64(len(batch)))
	case q.ctx.Err() != nil:
		q.discard(batch, "record traffic abandoned at shutdown", err)
	case len(batch) == 1:
		q.discard(batch, "record traffic discarded after retrying", err)
	default:
		q.log.Warn("record traffic batch kept failing, writing its records one by one",
			"records", len(batch), "err", err)
		for _, rec := range batch {
			attempt, cancel := context.WithTimeout(q.ctx, q.opts.AttemptTimeout)
			err := q.store.AppendTraffic(attempt, rec)
			cancel()
			if err != nil {
				q.discard([]domain.TrafficRecord{rec}, "record traffic discarded after retrying", err)
				continue
			}
			q.written.Add(1)
		}
	}
}

// retry runs attempt until it succeeds, RetryFor runs out, or the queue is
// shut down, backing off exponentially between attempts. It returns the
// last error.
func (q *Queue) retry(attempt func(context.Context) error) error {
	giveUp := time.Now().Add(q.opts.RetryFor)
	backoff := q.opts.MinBackoff
	for {
		ctx, cancel := context.WithTimeout(q.ctx, q.opts.AttemptTimeout)
		err := attempt(ctx)
		cancel()
		if err == nil || q.ctx.Err() != nil || time.Now().Add(backoff).After(giveUp) {
			return err
		}
		q.retries.Add(1)
		q.log.Warn("record traffic retrying", "backoff", backoff, "err", err)
		select {
		case <-time.After(backoff):
		case <-q.ctx.Done():
			return err
		}
		backoff = min(2*backoff, q.opts.MaxBackoff)
	}
}

func (q *Queue) discard(recs []domain.TrafficRecord, msg string, err error) {
	q.discarded.Add(uint64(len(recs)))
	for _, rec := range recs {
		q.log.Error(msg, "id", rec.ID, "path", rec.Path, "retried_for", q.opts.RetryFor, "err", err)
	}
}
