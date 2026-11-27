package support

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/cucumber/godog"

	_ "modernc.org/sqlite" // the store's own driver, for the lock-holding connection

	"github.com/brienze1/lyrebird/internal/usecase"
)

// recordingState backs traffic_recording.feature: a store made slow from
// the outside, a burst of requests timed to body EOF, and the recorder's
// own drop counter read over the control plane.
type recordingState struct {
	s *appState

	// slowest is the longest any request of the last burst took, measured
	// to body EOF — headers alone arrive before the record is written even
	// on the old synchronous path, so only a full read proves the client
	// was not kept waiting on the store.
	slowest time.Duration
}

// RegisterRecordingSteps wires traffic_recording.feature.
func RegisterRecordingSteps(sc *godog.ScenarioContext, s *appState) {
	r := &recordingState{s: s}
	sc.Step(`^the record queue size is configured to (\d+)$`, r.recordQueueSizeIsConfiguredTo)
	sc.Step(`^another connection holds the store's write lock for "([^"]*)"$`, r.anotherConnectionHoldsTheWriteLockFor)
	sc.Step(`^I send (\d+) GET requests to "([^"]*)" on the data plane with host "([^"]*)"$`, r.iSendGETRequests)
	sc.Step(`^every one of those responses was read in full within "([^"]*)"$`, r.everyResponseWasReadWithin)
	sc.Step(`^partition "([^"]*)" holds (\d+) recorded requests to "([^"]*)" within "([^"]*)"$`, r.partitionHoldsRecordedRequests)
	sc.Step(`^the recorder reports (\d+) dropped records$`, r.theRecorderReportsDropped)
	sc.Step(`^the recorder reports at least (\d+) dropped records?$`, r.theRecorderReportsAtLeastDropped)
	sc.Step(`^recorded plus dropped requests to "([^"]*)" in partition "([^"]*)" add up to (\d+) within "([^"]*)"$`,
		r.recordedPlusDroppedAddUpTo)
}

func (r *recordingState) recordQueueSizeIsConfiguredTo(n int) error {
	r.s.recordQueueSize = n
	return nil
}

// anotherConnectionHoldsTheWriteLockFor makes the store slow the way a busy
// disk or a long transaction does: a second connection to the same file
// takes SQLite's write lock and keeps it. Every insert the store attempts
// meanwhile waits out its busy timeout (5 s) and fails — the exact
// condition that used to cost the record.
func (r *recordingState) anotherConnectionHoldsTheWriteLockFor(ctx context.Context, raw string) error {
	hold, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("parse hold %q: %w", raw, err)
	}
	db, err := sql.Open("sqlite", r.s.dbPath)
	if err != nil {
		return fmt.Errorf("open lock holder: %w", err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return fmt.Errorf("lock holder conn: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		_ = conn.Close()
		_ = db.Close()
		return fmt.Errorf("take write lock: %w", err)
	}
	released := make(chan struct{})
	release := func() {
		select {
		case <-released:
			return
		default:
		}
		close(released)
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		_ = conn.Close()
		_ = db.Close()
	}
	timer := time.AfterFunc(hold, release)
	// The lock must be gone before the app shuts down, whatever the
	// scenario's outcome, or Shutdown's drain waits on it.
	r.s.preShutdownCleanup = append(r.s.preShutdownCleanup, func() {
		timer.Stop()
		release()
	})
	return nil
}

func (r *recordingState) iSendGETRequests(ctx context.Context, n int, path, host string) error {
	client := &http.Client{Timeout: 30 * time.Second}
	r.slowest = 0
	for i := 0; i < n; i++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+r.s.app.DataAddr()+path, nil)
		if err != nil {
			return err
		}
		req.Host = host
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("request %d: %w", i+1, err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return fmt.Errorf("read response %d: %w", i+1, err)
		}
		if took := time.Since(start); took > r.slowest {
			r.slowest = took
		}
	}
	return nil
}

func (r *recordingState) everyResponseWasReadWithin(raw string) error {
	limit, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("parse limit %q: %w", raw, err)
	}
	if r.slowest > limit {
		return fmt.Errorf("the slowest response took %s to read in full, want at most %s", r.slowest, limit)
	}
	return nil
}

func (r *recordingState) countRecorded(ctx context.Context, partition, path string) (int, error) {
	list, err := r.s.app.Store.ListTraffic(ctx, partition, usecase.TrafficFilter{PathPrefix: path})
	if err != nil {
		return 0, fmt.Errorf("list traffic: %w", err)
	}
	return len(list), nil
}

func (r *recordingState) partitionHoldsRecordedRequests(ctx context.Context, partition string, want int, path, raw string) error {
	within, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("parse within %q: %w", raw, err)
	}
	deadline := time.Now().Add(within)
	got := 0
	for {
		if got, err = r.countRecorded(ctx, partition, path); err != nil {
			return err
		}
		if got == want || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got != want {
		return fmt.Errorf("partition %q holds %d recorded requests to %q after %s, want %d", partition, got, path, within, want)
	}
	return nil
}

type recorderStats struct {
	Queued    int    `json:"queued"`
	Capacity  int    `json:"capacity"`
	Written   uint64 `json:"written"`
	Retries   uint64 `json:"retries"`
	Dropped   uint64 `json:"dropped"`
	Discarded uint64 `json:"discarded"`
}

func (r *recordingState) recorderStats(ctx context.Context) (recorderStats, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+r.s.app.ControlAddr()+"/__lyrebird/recorder", nil)
	if err != nil {
		return recorderStats{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return recorderStats{}, fmt.Errorf("GET /__lyrebird/recorder: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return recorderStats{}, fmt.Errorf("GET /__lyrebird/recorder: status %d: %s", resp.StatusCode, body)
	}
	var st recorderStats
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return recorderStats{}, fmt.Errorf("decode recorder stats: %w", err)
	}
	return st, nil
}

func (r *recordingState) theRecorderReportsDropped(ctx context.Context, want int) error {
	st, err := r.recorderStats(ctx)
	if err != nil {
		return err
	}
	if st.Dropped != uint64(want) {
		return fmt.Errorf("recorder reports %d dropped, want %d (stats %+v)", st.Dropped, want, st)
	}
	return nil
}

func (r *recordingState) theRecorderReportsAtLeastDropped(ctx context.Context, want int) error {
	st, err := r.recorderStats(ctx)
	if err != nil {
		return err
	}
	if st.Dropped < uint64(want) {
		return fmt.Errorf("recorder reports %d dropped, want at least %d (stats %+v)", st.Dropped, want, st)
	}
	return nil
}

// recordedPlusDroppedAddUpTo is the accounting promise: once the store
// recovers, every request is either in the log or in the drop count —
// nothing vanishes without a trace.
func (r *recordingState) recordedPlusDroppedAddUpTo(ctx context.Context, path, partition string, want int, raw string) error {
	within, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("parse within %q: %w", raw, err)
	}
	deadline := time.Now().Add(within)
	for {
		recorded, err := r.countRecorded(ctx, partition, path)
		if err != nil {
			return err
		}
		st, err := r.recorderStats(ctx)
		if err != nil {
			return err
		}
		if recorded+int(st.Dropped) == want {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("after %s: %d recorded + %d dropped = %d, want %d (stats %+v)",
				within, recorded, st.Dropped, recorded+int(st.Dropped), want, st)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
