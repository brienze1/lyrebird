package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/brienze1/lyrebird/internal/domain"
	"github.com/brienze1/lyrebird/internal/usecase"
)

func sampleTraffic(id, partition string, ts time.Time) domain.TrafficRecord {
	return domain.TrafficRecord{
		ID: id, Partition: partition, Timestamp: ts,
		Method: "GET", Host: "example.com", Path: "/foo",
		Request: []byte(`{"headers":{},"body":null}`), Decision: domain.DecisionProxied,
		Response: []byte(`{"headers":{},"body":null}`), Status: 200, LatencyMS: 5,
	}
}

func TestAppendThenGetTrafficRoundTrip(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	mockID := "mock-1"
	rec := sampleTraffic("t1", "default", time.Now())
	rec.MatchedMockID = &mockID

	if err := st.AppendTraffic(ctx, rec); err != nil {
		t.Fatalf("AppendTraffic(): %v", err)
	}

	got, err := st.GetTraffic(ctx, "default", "t1")
	if err != nil {
		t.Fatalf("GetTraffic(): %v", err)
	}
	if got.ID != rec.ID || got.Method != rec.Method || got.Status != rec.Status || got.Decision != rec.Decision {
		t.Errorf("GetTraffic() = %+v, want fields matching %+v", got, rec)
	}
	if got.MatchedMockID == nil || *got.MatchedMockID != mockID {
		t.Errorf("MatchedMockID = %v, want %q", got.MatchedMockID, mockID)
	}
	if string(got.Request) != string(rec.Request) || string(got.Response) != string(rec.Response) {
		t.Errorf("Request/Response blobs did not round-trip: got req=%s resp=%s", got.Request, got.Response)
	}
	// The "timestamp" column is documented (schema.sql) as unix millis, so a
	// round trip is only guaranteed at millisecond granularity, not the
	// original time.Now()'s nanosecond precision.
	if !got.Timestamp.Equal(rec.Timestamp.Truncate(time.Millisecond)) {
		t.Errorf("Timestamp = %v, want %v (truncated to ms)", got.Timestamp, rec.Timestamp.Truncate(time.Millisecond))
	}
}

func TestGetTrafficHandlesNilMatchedMockID(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	rec := sampleTraffic("t1", "default", time.Now()) // MatchedMockID left nil
	if err := st.AppendTraffic(ctx, rec); err != nil {
		t.Fatalf("AppendTraffic(): %v", err)
	}

	got, err := st.GetTraffic(ctx, "default", "t1")
	if err != nil {
		t.Fatalf("GetTraffic(): %v", err)
	}
	if got.MatchedMockID != nil {
		t.Errorf("MatchedMockID = %v, want nil", got.MatchedMockID)
	}
}

func TestGetTrafficNotFound(t *testing.T) {
	st := openTestStore(t)
	_, err := st.GetTraffic(context.Background(), "default", "does-not-exist")
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetTraffic() on missing id = %v, want ErrNotFound", err)
	}
}

func TestGetTrafficUndecryptableRowIsTreatedAsAbsent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lyrebird.db")
	sealerA := mustSealer(t)
	st, err := Open(context.Background(), path, sealerA, silentLogger())
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.AppendTraffic(context.Background(), sampleTraffic("t1", "default", time.Now())); err != nil {
		t.Fatalf("AppendTraffic(): %v", err)
	}

	// Reopen under a different key — same FR-029 discipline as the
	// disposability suite: undecryptable rows are absent, not errors.
	_ = st.Close()
	st2, err := Open(context.Background(), path, mustSealer(t), silentLogger())
	if err != nil {
		t.Fatalf("Open() with different key: %v", err)
	}
	defer func() { _ = st2.Close() }()

	_, err = st2.GetTraffic(context.Background(), "default", "t1")
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetTraffic() under a different key = %v, want ErrNotFound (treated as absent)", err)
	}
}

func TestListTrafficOrdersNewestFirstAndIsolatesByPartition(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	base := time.Now()

	if err := st.AppendTraffic(ctx, sampleTraffic("older", "default", base)); err != nil {
		t.Fatalf("AppendTraffic(older): %v", err)
	}
	if err := st.AppendTraffic(ctx, sampleTraffic("newer", "default", base.Add(time.Second))); err != nil {
		t.Fatalf("AppendTraffic(newer): %v", err)
	}
	if err := st.AppendTraffic(ctx, sampleTraffic("other-partition", "other", base)); err != nil {
		t.Fatalf("AppendTraffic(other-partition): %v", err)
	}

	got, err := st.ListTraffic(ctx, "default", usecase.TrafficFilter{})
	if err != nil {
		t.Fatalf("ListTraffic(): %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("ListTraffic(default) = %d records, want 2 (partition isolation)", len(got))
	}
	if got[0].ID != "newer" || got[1].ID != "older" {
		t.Fatalf("ListTraffic() order = [%s, %s], want [newer, older]", got[0].ID, got[1].ID)
	}
}

func TestListTrafficFiltersByStatusHostMethodAndPathPrefix(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	match := sampleTraffic("match", "default", time.Now())
	match.Status, match.Host, match.Method, match.Path = 404, "match.example.com", "POST", "/api/v1/thing"
	miss := sampleTraffic("miss", "default", time.Now())
	miss.Status, miss.Host, miss.Method, miss.Path = 200, "other.example.com", "GET", "/health"

	if err := st.AppendTraffic(ctx, match); err != nil {
		t.Fatalf("AppendTraffic(match): %v", err)
	}
	if err := st.AppendTraffic(ctx, miss); err != nil {
		t.Fatalf("AppendTraffic(miss): %v", err)
	}

	status404 := 404
	got, err := st.ListTraffic(ctx, "default", usecase.TrafficFilter{
		Status: &status404, Host: "match.example.com", Method: "POST", PathPrefix: "/api/",
	})
	if err != nil {
		t.Fatalf("ListTraffic(): %v", err)
	}
	if len(got) != 1 || got[0].ID != "match" {
		t.Fatalf("ListTraffic(filtered) = %+v, want just [match]", got)
	}
}

func TestListTrafficPathPrefixEscapesLikeMetacharacters(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	literal := sampleTraffic("literal", "default", time.Now())
	literal.Path = "/100%/done"
	decoy := sampleTraffic("decoy", "default", time.Now())
	decoy.Path = "/100X/done" // would also match if '%' were treated as a SQL wildcard instead of literal

	if err := st.AppendTraffic(ctx, literal); err != nil {
		t.Fatalf("AppendTraffic(literal): %v", err)
	}
	if err := st.AppendTraffic(ctx, decoy); err != nil {
		t.Fatalf("AppendTraffic(decoy): %v", err)
	}

	got, err := st.ListTraffic(ctx, "default", usecase.TrafficFilter{PathPrefix: "/100%/"})
	if err != nil {
		t.Fatalf("ListTraffic(): %v", err)
	}
	if len(got) != 1 || got[0].ID != "literal" {
		t.Fatalf("ListTraffic(PathPrefix with literal %%) = %+v, want just [literal]", got)
	}
}

// TestAppendTrafficConcurrentCallsAllPersist exercises AppendTraffic under
// real concurrent load: the live proxy calls this method from many
// goroutines simultaneously (one per in-flight HTTP request), so a lost or
// corrupted write here would silently drop entries from the spy log. Each
// goroutine appends a distinct, uniquely-identifiable record; after all
// finish, ListTraffic must return exactly all of them, with each record's
// distinguishing fields intact — proving no write is lost, duplicated, or
// cross-contaminated with another record's fields under concurrent access.
// Like TestAdvanceScenarioConcurrentCallsConsumeDistinctIndexes in
// scenario_test.go, this proves Go-level race-freedom through store.Open's
// single-connection pool (db.SetMaxOpenConns(1)), not multi-connection
// SQLite atomicity.
func TestAppendTrafficConcurrentCallsAllPersist(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	const n = 50
	base := time.Now()
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := sampleTraffic(fmt.Sprintf("traffic-%d", i), "default", base.Add(time.Duration(i)*time.Millisecond))
			rec.Status = 200 + i
			rec.Path = fmt.Sprintf("/foo/%d", i)
			errs[i] = st.AppendTraffic(ctx, rec)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("AppendTraffic() goroutine %d: %v", i, err)
		}
	}

	got, err := st.ListTraffic(ctx, "default", usecase.TrafficFilter{Limit: n + 10})
	if err != nil {
		t.Fatalf("ListTraffic(): %v", err)
	}
	if len(got) != n {
		t.Fatalf("ListTraffic() returned %d records, want %d (some concurrent writes lost or duplicated)", len(got), n)
	}

	byID := make(map[string]domain.TrafficRecord, n)
	for _, rec := range got {
		if _, dup := byID[rec.ID]; dup {
			t.Fatalf("duplicate record id %q in ListTraffic() result", rec.ID)
		}
		byID[rec.ID] = rec
	}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("traffic-%d", i)
		rec, ok := byID[id]
		if !ok {
			t.Fatalf("record %q missing from ListTraffic() result after concurrent AppendTraffic calls", id)
		}
		wantStatus := 200 + i
		wantPath := fmt.Sprintf("/foo/%d", i)
		if rec.Status != wantStatus || rec.Path != wantPath {
			t.Errorf("record %q = {Status: %d, Path: %s}, want {Status: %d, Path: %s} (cross-contamination between concurrent writes)",
				id, rec.Status, rec.Path, wantStatus, wantPath)
		}
	}
}

func TestClearTrafficOnlyAffectsItsPartition(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	if err := st.AppendTraffic(ctx, sampleTraffic("a", "default", time.Now())); err != nil {
		t.Fatalf("AppendTraffic(a): %v", err)
	}
	if err := st.AppendTraffic(ctx, sampleTraffic("b", "other", time.Now())); err != nil {
		t.Fatalf("AppendTraffic(b): %v", err)
	}

	if err := st.ClearTraffic(ctx, "default"); err != nil {
		t.Fatalf("ClearTraffic(): %v", err)
	}

	gotDefault, err := st.ListTraffic(ctx, "default", usecase.TrafficFilter{})
	if err != nil || len(gotDefault) != 0 {
		t.Fatalf("ListTraffic(default) after clear = %+v, %v, want empty", gotDefault, err)
	}
	gotOther, err := st.ListTraffic(ctx, "other", usecase.TrafficFilter{})
	if err != nil || len(gotOther) != 1 {
		t.Fatalf("ListTraffic(other) after clearing default = %+v, %v, want untouched", gotOther, err)
	}
}

func TestListTrafficFiltersByMatchedMockID(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	now := time.Now()

	mine, other := "mock-mine", "mock-other"
	a := sampleTraffic("a", "default", now)
	a.MatchedMockID = &mine
	b := sampleTraffic("b", "default", now.Add(time.Millisecond))
	b.MatchedMockID = &other
	c := sampleTraffic("c", "default", now.Add(2*time.Millisecond)) // proxied, no mock
	d := sampleTraffic("d", "team-b", now.Add(3*time.Millisecond))
	d.MatchedMockID = &mine
	for _, rec := range []domain.TrafficRecord{a, b, c, d} {
		if err := st.AppendTraffic(ctx, rec); err != nil {
			t.Fatalf("AppendTraffic(%s): %v", rec.ID, err)
		}
	}

	got, err := st.ListTraffic(ctx, "default", usecase.TrafficFilter{MatchedMockID: mine})
	if err != nil {
		t.Fatalf("ListTraffic(): %v", err)
	}
	if len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("ListTraffic(matched_mock_id=%s) = %d records, want only \"a\"", mine, len(got))
	}

	all, err := st.ListTraffic(ctx, "default", usecase.TrafficFilter{})
	if err != nil {
		t.Fatalf("ListTraffic(): %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("unfiltered = %d records, want 3", len(all))
	}
}

// TestPruneCadenceTrafficKeepsOnlyTheNewestTicks proves the bound on a
// cadence's own records: of an endpoint's cadence ticks (EMIT, stream,
// mocked, no matched mock) only the newest keep survive, while every record
// of any other shape — a plain injection, a rule-answered emission, an
// inbound frame, the same shape on another endpoint or in another space — is
// left exactly where it was.
func TestPruneCadenceTrafficKeepsOnlyTheNewestTicks(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	base := time.UnixMilli(1_700_000_000_000)

	stream := func(id, partition, path, method string, decision domain.Decision, mockID *string, at int) domain.TrafficRecord {
		return domain.TrafficRecord{
			ID: id, Partition: partition, Timestamp: base.Add(time.Duration(at) * time.Millisecond),
			Method: method, Host: domain.StreamHost, Path: path, Decision: decision, MatchedMockID: mockID,
		}
	}
	rule := "rule-1"
	var all []domain.TrafficRecord
	for i := 0; i < 10; i++ {
		all = append(all, stream(fmt.Sprintf("tick-%d", i), "cb5", "/gps", domain.StreamDirectionEmit, domain.DecisionMocked, nil, i*2))
	}
	keepers := []domain.TrafficRecord{
		stream("injected", "cb5", "/gps", domain.StreamDirectionEmit, domain.DecisionNotConfigured, nil, 1),
		stream("answered", "cb5", "/gps", domain.StreamDirectionEmit, domain.DecisionMocked, &rule, 3),
		stream("inbound", "cb5", "/gps", domain.StreamDirectionIn, domain.DecisionMocked, nil, 5),
		stream("other-endpoint", "cb5", "/spp", domain.StreamDirectionEmit, domain.DecisionMocked, nil, 0),
		stream("other-space", "default", "/gps", domain.StreamDirectionEmit, domain.DecisionMocked, nil, 0),
	}
	for _, r := range append(all, keepers...) {
		if err := st.AppendTraffic(ctx, r); err != nil {
			t.Fatalf("AppendTraffic(%s): %v", r.ID, err)
		}
	}

	if err := st.PruneCadenceTraffic(ctx, "cb5", "/gps", 3); err != nil {
		t.Fatalf("PruneCadenceTraffic(): %v", err)
	}

	for i := 0; i < 10; i++ {
		_, err := st.GetTraffic(ctx, "cb5", fmt.Sprintf("tick-%d", i))
		kept := err == nil
		if want := i >= 7; kept != want {
			t.Errorf("tick-%d kept = %v, want %v (only the newest 3 ticks survive)", i, kept, want)
		}
	}
	for _, r := range keepers {
		if _, err := st.GetTraffic(ctx, r.Partition, r.ID); err != nil {
			t.Errorf("%s was pruned (%v); only cadence ticks on this endpoint and space may be", r.ID, err)
		}
	}

	if err := st.PruneCadenceTraffic(ctx, "cb5", "/gps", 0); err != nil {
		t.Fatalf("PruneCadenceTraffic(keep=0): %v", err)
	}
	if _, err := st.GetTraffic(ctx, "cb5", "tick-9"); err != nil {
		t.Errorf("keep=0 deleted a tick (%v); it must delete nothing", err)
	}
}

// The record queue retries an append whose attempt timed out, and that
// attempt may still have committed: the retry must land as a no-op, never
// as an error that would make the queue retry a stored record forever.
func TestAppendTrafficTwiceWithTheSameIDStoresItOnce(t *testing.T) {
	// Arrange
	st := openTestStore(t)
	ctx := context.Background()
	rec := sampleTraffic("t-retry", "default", time.Now())

	// Act
	first := st.AppendTraffic(ctx, rec)
	second := st.AppendTraffic(ctx, rec)

	// Assert
	if first != nil || second != nil {
		t.Fatalf("AppendTraffic twice = %v, %v; want both nil", first, second)
	}
	list, err := st.ListTraffic(ctx, "default", usecase.TrafficFilter{})
	if err != nil {
		t.Fatalf("ListTraffic(): %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("stored %d records, want 1", len(list))
	}
}

func trafficCount(t *testing.T, st *Store) int {
	t.Helper()
	var n int
	if err := st.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM traffic`).Scan(&n); err != nil {
		t.Fatalf("count traffic: %v", err)
	}
	return n
}

func TestAppendTrafficBatchCommitsEveryRecordAtOnce(t *testing.T) {
	// Arrange
	st := openTestStore(t)
	ctx := context.Background()
	now := time.Now()
	batch := []domain.TrafficRecord{
		sampleTraffic("b1", "default", now),
		sampleTraffic("b2", "default", now.Add(time.Millisecond)),
		sampleTraffic("b3", "other", now.Add(2*time.Millisecond)),
	}

	// Act
	if err := st.AppendTrafficBatch(ctx, batch); err != nil {
		t.Fatalf("AppendTrafficBatch(): %v", err)
	}

	// Assert: every record is stored and reads back decrypted.
	if n := trafficCount(t, st); n != 3 {
		t.Fatalf("traffic rows = %d, want 3", n)
	}
	for _, r := range batch {
		got, err := st.GetTraffic(ctx, r.Partition, r.ID)
		if err != nil || string(got.Request) != string(r.Request) {
			t.Fatalf("GetTraffic(%s) = %+v, %v; want it stored", r.ID, got, err)
		}
	}
}

func TestAppendTrafficBatchStoresNothingWhenOneRecordFails(t *testing.T) {
	// Arrange: the database refuses one record of the batch, the way a
	// failing write mid-transaction would.
	st := openTestStore(t)
	ctx := context.Background()
	if _, err := st.db.ExecContext(ctx, `
		CREATE TRIGGER refuse_poison BEFORE INSERT ON traffic
		WHEN NEW.id = 'poison' BEGIN SELECT RAISE(ABORT, 'poison record'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	now := time.Now()
	batch := []domain.TrafficRecord{
		sampleTraffic("ok1", "default", now),
		sampleTraffic("poison", "default", now),
		sampleTraffic("ok2", "default", now),
	}

	// Act
	err := st.AppendTrafficBatch(ctx, batch)

	// Assert: the whole batch rolled back.
	if err == nil {
		t.Fatal("AppendTrafficBatch() = nil, want the refused record's error")
	}
	if n := trafficCount(t, st); n != 0 {
		t.Fatalf("traffic rows = %d after a failed batch, want 0 (all or nothing)", n)
	}
}

func TestAppendTrafficBatchRetriedAfterItCommittedAddsNoDuplicates(t *testing.T) {
	// Arrange: a batch that did commit, though its caller saw a timeout.
	st := openTestStore(t)
	ctx := context.Background()
	now := time.Now()
	batch := []domain.TrafficRecord{sampleTraffic("d1", "default", now), sampleTraffic("d2", "default", now)}
	if err := st.AppendTrafficBatch(ctx, batch); err != nil {
		t.Fatalf("first AppendTrafficBatch(): %v", err)
	}

	// Act: the retry carries the same records, plus one that is new.
	retry := append(append([]domain.TrafficRecord(nil), batch...), sampleTraffic("d3", "default", now))
	if err := st.AppendTrafficBatch(ctx, retry); err != nil {
		t.Fatalf("retried AppendTrafficBatch(): %v", err)
	}

	// Assert
	if n := trafficCount(t, st); n != 3 {
		t.Fatalf("traffic rows = %d, want 3 (d1, d2 once each, plus d3)", n)
	}
}
