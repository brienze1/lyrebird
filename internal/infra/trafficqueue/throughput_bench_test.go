package trafficqueue_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brienze1/lyrebird/internal/domain"
	"github.com/brienze1/lyrebird/internal/infra/crypto"
	"github.com/brienze1/lyrebird/internal/infra/store"
	"github.com/brienze1/lyrebird/internal/infra/trafficqueue"
	"github.com/brienze1/lyrebird/internal/usecase"
)

// BenchmarkRecorderThroughputUnderLoad measures how fast the recorder drains
// a backlog into a real store while the host is busy: every CPU has a spinner,
// and readers poll the traffic log the way a test suite does (a list since a
// recent point, then each record by id). The store starts with 10k records.
// Bodies are mixed: mostly small JSON, 2% of 1 MiB.
//
// Reported metric: records/s from the first enqueue to the flush.
func BenchmarkRecorderThroughputUnderLoad(b *testing.B) {
	for _, readers := range []int{0, 16} {
		b.Run(fmt.Sprintf("readers=%d", readers), func(b *testing.B) {
			benchThroughput(b, readers)
		})
	}
}

const (
	benchPrefill = 10_000
	benchBacklog = 500
)

func benchRecord(n int, id string, at time.Time) domain.TrafficRecord {
	size := 1024
	if n%50 == 0 {
		size = 1 << 20
	}
	body := make([]byte, size)
	for i := range body {
		body[i] = byte('a' + i%26)
	}
	return domain.TrafficRecord{
		ID: id, Partition: "default", Timestamp: at, Method: "POST", Host: "bench:8080", Path: "/emails",
		Request: body, Response: []byte(`{"id":"x"}`), Decision: domain.DecisionMocked, Status: 200,
	}
}

func benchThroughput(b *testing.B, readers int) {
	ctx := context.Background()
	key, err := crypto.NewRandomKey()
	if err != nil {
		b.Fatal(err)
	}
	sealer, err := crypto.New(key)
	if err != nil {
		b.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(ctx, filepath.Join(b.TempDir(), "bench.db"), sealer, log)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	start := time.Now().Add(-time.Hour)
	for i := range benchPrefill {
		if err := st.AppendTraffic(ctx, benchRecord(i, fmt.Sprintf("pre-%d", i), start.Add(time.Duration(i)*time.Millisecond))); err != nil {
			b.Fatal(err)
		}
	}
	recent := start.Add(time.Duration(benchPrefill-300) * time.Millisecond)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range runtime.NumCPU() {
		wg.Go(func() {
			x := 0
			for {
				select {
				case <-stop:
					return
				default:
				}
				for i := range 100_000 {
					x += i
				}
			}
		})
	}
	var reads atomic.Int64
	for range readers {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				recs, err := st.ListTraffic(ctx, "default", usecase.TrafficFilter{Since: &recent})
				if err != nil {
					return
				}
				for _, r := range recs[:min(5, len(recs))] {
					_, _ = st.GetTraffic(ctx, "default", r.ID)
				}
				reads.Add(1)
			}
		})
	}

	b.ResetTimer()
	var total time.Duration
	written := 0
	for n := range b.N {
		q := trafficqueue.New(st, trafficqueue.Options{Capacity: benchBacklog, MaxBytes: 1 << 30}, log)
		t0 := time.Now()
		for i := range benchBacklog {
			if !q.Enqueue(benchRecord(i, fmt.Sprintf("b%d-%d", n, i), time.Now())) {
				b.Fatal("enqueue refused")
			}
		}
		fctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		if err := q.Flush(fctx); err != nil {
			b.Fatal(err)
		}
		cancel()
		total += time.Since(t0)
		written += benchBacklog
		_ = q.Close(ctx)
	}
	b.StopTimer()
	close(stop)
	wg.Wait()
	b.ReportMetric(float64(written)/total.Seconds(), "records/s")
	b.ReportMetric(float64(reads.Load())/total.Seconds(), "reads/s")
}
