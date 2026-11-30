package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/brienze1/lyrebird/internal/domain"
	"github.com/brienze1/lyrebird/internal/usecase"
)

// AppendTraffic persists one recorded interaction (FR-002). Request/Response
// are opaque, already-encoded blobs (see usecase.RecordedMessage) — the
// store only encrypts and stores them, it does not interpret their content.
// Appending a record whose ID is already stored is a no-op, not an error:
// the record queue retries an append that timed out, and that append may
// still have committed.
func (s *Store) AppendTraffic(ctx context.Context, t domain.TrafficRecord) error {
	return s.AppendTrafficBatch(ctx, []domain.TrafficRecord{t})
}

const insertTrafficSQL = `
	INSERT INTO traffic (id, "partition", "timestamp", method, host, path, status, latency_ms,
	                      decision, matched_mock_id, request_blob, response_blob)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO NOTHING`

// AppendTrafficBatch writes every record in ts in one transaction: all of
// them or none. Sealing happens before the transaction opens, so the single
// writer connection is held for the inserts alone. A record whose id is
// already stored is skipped (ON CONFLICT DO NOTHING), which makes retrying a
// batch whose earlier attempt did commit harmless.
func (s *Store) AppendTrafficBatch(ctx context.Context, ts []domain.TrafficRecord) error {
	if len(ts) == 0 {
		return nil
	}
	type sealed struct{ req, resp []byte }
	blobs := make([]sealed, len(ts))
	for i, t := range ts {
		req, err := s.sealer.Seal(t.Request)
		if err != nil {
			return fmt.Errorf("store: seal traffic request: %w", err)
		}
		resp, err := s.sealer.Seal(t.Response)
		if err != nil {
			return fmt.Errorf("store: seal traffic response: %w", err)
		}
		blobs[i] = sealed{req, resp}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: append traffic: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, insertTrafficSQL)
	if err != nil {
		return fmt.Errorf("store: append traffic: prepare: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for i, t := range ts {
		if _, err := stmt.ExecContext(ctx,
			t.ID, t.Partition, t.Timestamp.UnixMilli(), t.Method, t.Host, t.Path, t.Status, t.LatencyMS,
			string(t.Decision), t.MatchedMockID, blobs[i].req, blobs[i].resp,
		); err != nil {
			return fmt.Errorf("store: append traffic: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: append traffic: commit: %w", err)
	}
	return nil
}

// GetTraffic returns one traffic record by id. A row whose request or
// response blob fails to decrypt under the active key is treated as absent
// (domain.ErrNotFound), never as an error — FR-029, same discipline as
// decryptOrAbsent everywhere else in this package.
func (s *Store) GetTraffic(ctx context.Context, partition, id string) (domain.TrafficRecord, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, "partition", "timestamp", method, host, path, status, latency_ms, decision,
		       matched_mock_id, request_blob, response_blob
		FROM traffic WHERE "partition" = ? AND id = ?`, partition, id)

	rec, reqBlob, respBlob, err := scanTrafficRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TrafficRecord{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.TrafficRecord{}, fmt.Errorf("store: get traffic: %w", err)
	}

	reqPT, ok := s.decryptOrAbsent(reqBlob, "traffic id="+id+" request")
	if !ok {
		return domain.TrafficRecord{}, domain.ErrNotFound
	}
	respPT, ok := s.decryptOrAbsent(respBlob, "traffic id="+id+" response")
	if !ok {
		return domain.TrafficRecord{}, domain.ErrNotFound
	}
	rec.Request, rec.Response = reqPT, respPT
	return rec, nil
}

// ListTraffic returns traffic records in partition matching filter, newest
// first. A row that fails to decrypt is silently skipped, never surfaced as
// a list error (FR-029). filter.Limit is assumed non-negative here: a
// negative Limit is already rejected by usecase.ListTraffic.Execute before
// this method is ever called, so the gate below only needs to distinguish
// "positive" (apply LIMIT) from "0/unbounded" (no LIMIT clause).
func (s *Store) ListTraffic(ctx context.Context, partition string, filter usecase.TrafficFilter) ([]domain.TrafficRecord, error) {
	q := `SELECT id, "partition", "timestamp", method, host, path, status, latency_ms, decision,
	             matched_mock_id, request_blob, response_blob
	      FROM traffic WHERE "partition" = ?`
	args := []any{partition}

	if filter.Method != "" {
		q += ` AND method = ?`
		args = append(args, filter.Method)
	}
	if filter.Host != "" {
		q += ` AND host = ?`
		args = append(args, filter.Host)
	}
	if filter.PathPrefix != "" {
		q += ` AND path LIKE ? ESCAPE '\'`
		args = append(args, escapeLike(filter.PathPrefix)+"%")
	}
	if filter.Status != nil {
		q += ` AND status = ?`
		args = append(args, *filter.Status)
	}
	if filter.MatchedMockID != "" {
		q += ` AND matched_mock_id = ?`
		args = append(args, filter.MatchedMockID)
	}
	if filter.Since != nil {
		q += ` AND "timestamp" >= ?`
		args = append(args, filter.Since.UnixMilli())
	}
	if filter.Until != nil {
		q += ` AND "timestamp" <= ?`
		args = append(args, filter.Until.UnixMilli())
	}
	q += ` ORDER BY "timestamp" DESC`
	if filter.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, filter.Limit)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list traffic: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []domain.TrafficRecord
	for rows.Next() {
		rec, reqBlob, respBlob, err := scanTrafficRow(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan traffic row: %w", err)
		}
		reqPT, ok := s.decryptOrAbsent(reqBlob, "traffic id="+rec.ID+" request")
		if !ok {
			continue
		}
		respPT, ok := s.decryptOrAbsent(respBlob, "traffic id="+rec.ID+" response")
		if !ok {
			continue
		}
		rec.Request, rec.Response = reqPT, respPT
		out = append(out, rec)
	}
	return out, rows.Err()
}

// PruneCadenceTraffic keeps only the newest keep cadence-tick records on one
// stream endpoint in partition, deleting the older ones. A cadence tick is
// identified by the shape the byte-stream plane gives it and nothing else
// does (streamplane's cadence loop, guarded by its AC-2 test): an EMIT on
// host "stream", decision "mocked", with NO matched mock — a plain injection
// is not_configured, and an emission a rule answered carries the rule's id.
// So no frame a scenario caused is ever touched. keep <= 0 deletes nothing.
func (s *Store) PruneCadenceTraffic(ctx context.Context, partition, path string, keep int) error {
	if keep <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM traffic
		WHERE "partition" = ? AND host = ? AND path = ? AND method = ? AND decision = ?
		  AND matched_mock_id IS NULL
		  AND "timestamp" < (
		    SELECT "timestamp" FROM traffic
		    WHERE "partition" = ? AND host = ? AND path = ? AND method = ? AND decision = ?
		      AND matched_mock_id IS NULL
		    ORDER BY "timestamp" DESC LIMIT 1 OFFSET ?)`,
		partition, domain.StreamHost, path, domain.StreamDirectionEmit, string(domain.DecisionMocked),
		partition, domain.StreamHost, path, domain.StreamDirectionEmit, string(domain.DecisionMocked),
		keep-1,
	)
	if err != nil {
		return fmt.Errorf("store: prune cadence traffic: %w", err)
	}
	return nil
}

// ClearTraffic deletes every traffic record in partition.
func (s *Store) ClearTraffic(ctx context.Context, partition string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM traffic WHERE "partition" = ?`, partition)
	if err != nil {
		return fmt.Errorf("store: clear traffic: %w", err)
	}
	return nil
}

// rowScanner is satisfied by both *sql.Row (GetTraffic) and *sql.Rows
// (ListTraffic's iteration), letting one scan function serve both.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanTrafficRow(sc rowScanner) (domain.TrafficRecord, []byte, []byte, error) {
	var (
		rec               domain.TrafficRecord
		timestampMillis   int64
		decision          string
		matchedMockID     sql.NullString
		reqBlob, respBlob []byte
	)
	err := sc.Scan(
		&rec.ID, &rec.Partition, &timestampMillis, &rec.Method, &rec.Host, &rec.Path,
		&rec.Status, &rec.LatencyMS, &decision, &matchedMockID, &reqBlob, &respBlob,
	)
	if err != nil {
		return domain.TrafficRecord{}, nil, nil, err
	}
	rec.Timestamp = time.UnixMilli(timestampMillis)
	rec.Decision = domain.Decision(decision)
	if matchedMockID.Valid {
		id := matchedMockID.String
		rec.MatchedMockID = &id
	}
	return rec, reqBlob, respBlob, nil
}

// escapeLike escapes SQL LIKE metacharacters so a caller-supplied path
// prefix containing a literal '%' or '_' is matched literally, not as a
// wildcard.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
