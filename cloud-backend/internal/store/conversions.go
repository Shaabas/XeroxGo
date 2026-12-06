package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrConversionFenced = errors.New("conversion attempt fenced or already finalized")

// ConversionStatus represents the lifecycle state of an asynchronous conversion job.
type ConversionStatus string

const (
	ConversionStatusQueued     ConversionStatus = "queued"
	ConversionStatusProcessing ConversionStatus = "processing"
	ConversionStatusCompleted  ConversionStatus = "completed"
	ConversionStatusFailed     ConversionStatus = "failed"
)

// IsValidConversionStatus validates whether status string is an accepted ConversionStatus.
func IsValidConversionStatus(s ConversionStatus) bool {
	switch s {
	case ConversionStatusQueued, ConversionStatusProcessing, ConversionStatusCompleted, ConversionStatusFailed:
		return true
	default:
		return false
	}
}

// ConversionJob encapsulates the state and metadata of an Office document conversion job.
type ConversionJob struct {
	ID               string           `json:"job_id"`
	Token            string           `json:"token,omitempty"`
	OriginalFilename string           `json:"original_filename"`
	FileSize         int64            `json:"file_size"`
	Status           ConversionStatus `json:"status"`
	ErrorMessage     string           `json:"error_message,omitempty"`
	InputPath        string           `json:"-"`
	OutputPath       string           `json:"-"`
	SourceObjectKey  string           `json:"-"`
	ResultObjectKey  string           `json:"-"`
	AttemptID        string           `json:"-"`
	AttemptSeq       int64            `json:"-"`
	WorkerID         string           `json:"-"`
	LeaseExpiresAt   time.Time        `json:"-"`
	CreatedAt        time.Time        `json:"created_at"`
	UpdatedAt        time.Time        `json:"updated_at"`
	ExpiresAt        time.Time        `json:"expires_at"`
}

// CreateConversion persists a new conversion job.
func (s *Store) CreateConversion(ctx context.Context, job ConversionJob) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("create conversion: store is closed or nil")
	}
	if ctx == nil {
		return fmt.Errorf("create conversion: context is nil")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("create conversion: %w", err)
	}

	if strings.TrimSpace(job.ID) == "" {
		return fmt.Errorf("create conversion: id cannot be empty")
	}
	if strings.TrimSpace(job.Token) == "" {
		return fmt.Errorf("create conversion: token cannot be empty")
	}
	if strings.TrimSpace(job.OriginalFilename) == "" {
		return fmt.Errorf("create conversion: original_filename cannot be empty")
	}
	if strings.TrimSpace(job.InputPath) == "" {
		return fmt.Errorf("create conversion: input_path cannot be empty")
	}
	if !IsValidConversionStatus(job.Status) {
		return fmt.Errorf("create conversion: invalid status %q", job.Status)
	}

	createdAt := job.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	} else {
		createdAt = createdAt.UTC()
	}

	updatedAt := job.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = createdAt
	} else {
		updatedAt = updatedAt.UTC()
	}

	expiresAt := job.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = createdAt.Add(1 * time.Hour)
	} else {
		expiresAt = expiresAt.UTC()
	}

	createdNS := createdAt.UnixNano()
	updatedNS := updatedAt.UnixNano()
	expiresNS := expiresAt.UnixNano()

	query := `
INSERT INTO conversions (
    id, token, original_filename, file_size, status, error_message, input_path, output_path, created_at_ns, updated_at_ns, expires_at_ns
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
`
	_, err := s.db.ExecContext(ctx, s.rebind(query),
		job.ID,
		job.Token,
		job.OriginalFilename,
		job.FileSize,
		string(job.Status),
		job.ErrorMessage,
		job.InputPath,
		job.OutputPath,
		createdNS,
		updatedNS,
		expiresNS,
	)
	if err != nil {
		return fmt.Errorf("create conversion: %w", err)
	}
	return nil
}

// GetConversion retrieves a conversion job by its ID. Returns (nil, nil) if not found.
func (s *Store) GetConversion(ctx context.Context, id string) (*ConversionJob, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("get conversion: store is closed or nil")
	}
	if ctx == nil {
		return nil, fmt.Errorf("get conversion: context is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("get conversion: %w", err)
	}
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("get conversion: id cannot be empty")
	}

	query := `
SELECT id, token, original_filename, file_size, status, error_message,
       input_path, output_path, source_object_key, result_object_key,
       attempt_id, attempt_seq, worker_id, lease_expires_at_ns,
       created_at_ns, updated_at_ns, expires_at_ns
FROM conversions
WHERE id = ?;
`
	row := s.db.QueryRowContext(ctx, s.rebind(query), id)

	var (
		resID           string
		token           string
		origName        string
		fileSize        int64
		statusStr       string
		errMsg          string
		inputPath       string
		outputPath      string
		sourceObjectKey string
		resultObjectKey string
		attemptID       string
		attemptSeq      int64
		workerID        string
		leaseNS         int64
		createdNS       int64
		updatedNS       int64
		expiresNS       int64
	)

	err := row.Scan(
		&resID,
		&token,
		&origName,
		&fileSize,
		&statusStr,
		&errMsg,
		&inputPath,
		&outputPath,
		&sourceObjectKey,
		&resultObjectKey,
		&attemptID,
		&attemptSeq,
		&workerID,
		&leaseNS,
		&createdNS,
		&updatedNS,
		&expiresNS,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get conversion: %w", err)
	}

	var leaseAt time.Time
	if leaseNS > 0 {
		leaseAt = time.Unix(0, leaseNS).UTC()
	}

	return &ConversionJob{
		ID:               resID,
		Token:            token,
		OriginalFilename: origName,
		FileSize:         fileSize,
		Status:           ConversionStatus(statusStr),
		ErrorMessage:     errMsg,
		InputPath:        inputPath,
		OutputPath:       outputPath,
		SourceObjectKey:  sourceObjectKey,
		ResultObjectKey:  resultObjectKey,
		AttemptID:        attemptID,
		AttemptSeq:       attemptSeq,
		WorkerID:         workerID,
		LeaseExpiresAt:   leaseAt,
		CreatedAt:        time.Unix(0, createdNS).UTC(),
		UpdatedAt:        time.Unix(0, updatedNS).UTC(),
		ExpiresAt:        time.Unix(0, expiresNS).UTC(),
	}, nil
}

// UpdateConversionStatus updates status, error message, and output path for a conversion job.
func (s *Store) UpdateConversionStatus(ctx context.Context, id string, status ConversionStatus, errorMsg string, outputPath string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("update conversion: store is closed or nil")
	}
	if ctx == nil {
		return fmt.Errorf("update conversion: context is nil")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("update conversion: %w", err)
	}
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("update conversion: id cannot be empty")
	}
	if !IsValidConversionStatus(status) {
		return fmt.Errorf("update conversion: invalid status %q", status)
	}

	updatedNS := time.Now().UTC().UnixNano()

	query := `
UPDATE conversions
SET status = ?, error_message = ?, output_path = CASE WHEN ? != '' THEN ? ELSE output_path END, updated_at_ns = ?
WHERE id = ?;
`
	res, err := s.db.ExecContext(ctx, s.rebind(query), string(status), errorMsg, outputPath, outputPath, updatedNS, id)
	if err != nil {
		return fmt.Errorf("update conversion: %w", err)
	}

	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update conversion: check rows affected: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("update conversion: job %q not found", id)
	}
	return nil
}

// ClaimNextQueuedConversion atomically finds and claims the oldest queued unexpired conversion job,
// setting its status to ConversionStatusProcessing. Returns (nil, nil) if no queued jobs are available.
func (s *Store) ClaimNextQueuedConversion(ctx context.Context) (*ConversionJob, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("claim next conversion: store is closed or nil")
	}
	if ctx == nil {
		return nil, fmt.Errorf("claim next conversion: context is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("claim next conversion: %w", err)
	}

	nowNS := time.Now().UTC().UnixNano()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("claim next conversion: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	findQuery := `
SELECT id, token, original_filename, file_size, status, error_message, input_path, output_path, created_at_ns, updated_at_ns, expires_at_ns
FROM conversions
WHERE status = 'queued' AND expires_at_ns > ?
ORDER BY created_at_ns ASC
LIMIT 1;
`
	row := tx.QueryRowContext(ctx, s.rebind(findQuery), nowNS)

	var (
		resID      string
		token      string
		origName   string
		fileSize   int64
		statusStr  string
		errMsg     string
		inputPath  string
		outputPath string
		createdNS  int64
		updatedNS  int64
		expiresNS  int64
	)

	err = row.Scan(
		&resID,
		&token,
		&origName,
		&fileSize,
		&statusStr,
		&errMsg,
		&inputPath,
		&outputPath,
		&createdNS,
		&updatedNS,
		&expiresNS,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claim next conversion: scan: %w", err)
	}

	claimQuery := `
UPDATE conversions
SET status = 'processing', updated_at_ns = ?
WHERE id = ? AND status = 'queued';
`
	updateRes, err := tx.ExecContext(ctx, s.rebind(claimQuery), nowNS, resID)
	if err != nil {
		return nil, fmt.Errorf("claim next conversion: update status: %w", err)
	}

	rowsAff, err := updateRes.RowsAffected()
	if err != nil || rowsAff == 0 {
		// Another worker claimed it concurrently; return nil to let caller retry
		return nil, nil
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("claim next conversion: commit tx: %w", err)
	}

	return &ConversionJob{
		ID:               resID,
		Token:            token,
		OriginalFilename: origName,
		FileSize:         fileSize,
		Status:           ConversionStatusProcessing,
		ErrorMessage:     errMsg,
		InputPath:        inputPath,
		OutputPath:       outputPath,
		CreatedAt:        time.Unix(0, createdNS).UTC(),
		UpdatedAt:        time.Unix(0, nowNS).UTC(),
		ExpiresAt:        time.Unix(0, expiresNS).UTC(),
	}, nil
}

// RecoverStaleConversions resets any job that was interrupted in 'processing' status
// back to 'queued' so it can be re-run following a server restart.
func (s *Store) RecoverStaleConversions(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("recover stale conversions: store is closed or nil")
	}
	if ctx == nil {
		return fmt.Errorf("recover stale conversions: context is nil")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("recover stale conversions: %w", err)
	}

	nowNS := time.Now().UTC().UnixNano()
	query := `
UPDATE conversions
SET status = 'queued', updated_at_ns = ?
WHERE status = 'processing';
`
	_, err := s.db.ExecContext(ctx, s.rebind(query), nowNS)
	if err != nil {
		return fmt.Errorf("recover stale conversions: %w", err)
	}
	return nil
}

// DeleteExpiredConversions deletes conversion records whose expires_at_ns is <= now,
// returning the file paths of all deleted jobs so disk cleanup can occur safely.
func (s *Store) DeleteExpiredConversions(ctx context.Context, now time.Time) ([]string, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("delete expired conversions: store is closed or nil")
	}
	if ctx == nil {
		return nil, fmt.Errorf("delete expired conversions: context is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("delete expired conversions: %w", err)
	}

	nowNS := now.UTC().UnixNano()

	// Query paths to delete first
	queryPaths := `
SELECT input_path, output_path
FROM conversions
WHERE expires_at_ns <= ?;
`
	rows, err := s.db.QueryContext(ctx, s.rebind(queryPaths), nowNS)
	if err != nil {
		return nil, fmt.Errorf("delete expired conversions: query paths: %w", err)
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var inPath, outPath string
		if err := rows.Scan(&inPath, &outPath); err == nil {
			if inPath != "" {
				paths = append(paths, inPath)
			}
			if outPath != "" {
				paths = append(paths, outPath)
			}
		}
	}
	_ = rows.Close()

	deleteQuery := `
DELETE FROM conversions
WHERE expires_at_ns <= ?;
`
	if _, err := s.db.ExecContext(ctx, s.rebind(deleteQuery), nowNS); err != nil {
		return nil, fmt.Errorf("delete expired conversions: delete rows: %w", err)
	}

	return paths, nil
}

// CreateConversionWithArtifact atomically publishes the staged CONVERSION_SOURCE artifact
// and inserts the queued conversion job in a single transaction.
func (s *Store) CreateConversionWithArtifact(ctx context.Context, job ConversionJob, operationID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("create conversion with artifact: store is closed or nil")
	}
	if ctx == nil || ctx.Err() != nil {
		return fmt.Errorf("create conversion with artifact: invalid context")
	}
	if strings.TrimSpace(job.ID) == "" || strings.TrimSpace(job.Token) == "" || strings.TrimSpace(job.SourceObjectKey) == "" || strings.TrimSpace(operationID) == "" {
		return fmt.Errorf("create conversion with artifact: id, token, source_object_key, and operationID are required")
	}

	createdAt := job.CreatedAt.UTC()
	if job.CreatedAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	expiresAt := job.ExpiresAt.UTC()
	if job.ExpiresAt.IsZero() {
		expiresAt = createdAt.Add(1 * time.Hour)
	}
	nowNS := createdAt.UnixNano()
	expiresNS := expiresAt.UnixNano()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("create conversion with artifact: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, updated_at_ns = ?, lease_expires_at_ns = 0
WHERE object_key = ?
  AND owner_id = ?
  AND kind = ?
  AND state = ?
  AND operation_id = ?
  AND (lease_expires_at_ns = 0 OR lease_expires_at_ns > ?);
`), ArtifactStateAvailable, nowNS, job.SourceObjectKey, job.ID, ArtifactKindConversionSource, ArtifactStateStaging, operationID, nowNS)
	if err != nil {
		return fmt.Errorf("create conversion with artifact: publish source: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil || rows != 1 {
		return fmt.Errorf("%w: conversion source artifact %q is missing, expired, or fenced", ErrArtifactConflict, job.SourceObjectKey)
	}

	_, err = tx.ExecContext(ctx, s.rebind(`
INSERT INTO conversions (
	id, token, original_filename, file_size, status, error_message,
	input_path, output_path, source_object_key, result_object_key,
	attempt_id, attempt_seq, worker_id, lease_expires_at_ns,
	created_at_ns, updated_at_ns, expires_at_ns
) VALUES (?, ?, ?, ?, ?, '', '', '', ?, '', '', 0, '', 0, ?, ?, ?);
`), job.ID, job.Token, job.OriginalFilename, job.FileSize, string(ConversionStatusQueued),
		job.SourceObjectKey, nowNS, nowNS, expiresNS)
	if err != nil {
		return fmt.Errorf("create conversion with artifact: insert conversion: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("create conversion with artifact: commit: %w", err)
	}
	return nil
}

// ClaimNextConversionAttempt enforces sequential (concurrency=1) conversion execution across
// overlapping workers/processes using database-backed leases and fenced attempt_seq increments.
func (s *Store) ClaimNextConversionAttempt(ctx context.Context, workerID, attemptID string, leaseDuration time.Duration, now time.Time) (*ConversionJob, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("claim conversion attempt: store is closed or nil")
	}
	if ctx == nil || ctx.Err() != nil {
		return nil, fmt.Errorf("claim conversion attempt: invalid context")
	}
	if strings.TrimSpace(workerID) == "" || strings.TrimSpace(attemptID) == "" {
		return nil, fmt.Errorf("claim conversion attempt: workerID and attemptID are required")
	}
	if leaseDuration <= 0 {
		leaseDuration = 2 * time.Minute
	}

	nowNS := now.UTC().UnixNano()
	leaseExpNS := now.UTC().Add(leaseDuration).UnixNano()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("claim conversion attempt: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if s.dialect == "postgres" {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(22617, hashtext('conversion_queue'));"); err != nil {
			return nil, fmt.Errorf("claim conversion attempt: acquire queue lock: %w", err)
		}
	}

	// Sequential invariant: if any conversion currently holds an unexpired processing lease, do not claim another.
	var activeCount int
	if err := tx.QueryRowContext(ctx, s.rebind(`
SELECT COUNT(1)
FROM conversions
WHERE status = 'processing' AND lease_expires_at_ns > ? AND expires_at_ns > ?;
`), nowNS, nowNS).Scan(&activeCount); err != nil {
		return nil, fmt.Errorf("claim conversion attempt: check active lease: %w", err)
	}
	if activeCount > 0 {
		return nil, nil
	}

	row := tx.QueryRowContext(ctx, s.rebind(`
SELECT id, token, original_filename, file_size, source_object_key, attempt_seq, created_at_ns, expires_at_ns
FROM conversions
WHERE expires_at_ns > ?
  AND (status = 'queued' OR (status = 'processing' AND lease_expires_at_ns <= ?))
ORDER BY created_at_ns ASC
LIMIT 1;
`), nowNS, nowNS)

	var (
		resID, token, origName, srcKey string
		fileSize, prevSeq, createdNS, expiresNS int64
	)
	if err := row.Scan(&resID, &token, &origName, &fileSize, &srcKey, &prevSeq, &createdNS, &expiresNS); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("claim conversion attempt: scan: %w", err)
	}

	nextSeq := prevSeq + 1
	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE conversions
SET status = 'processing',
    attempt_id = ?,
    attempt_seq = ?,
    worker_id = ?,
    lease_expires_at_ns = ?,
    updated_at_ns = ?
WHERE id = ?
  AND attempt_seq = ?
  AND (status = 'queued' OR (status = 'processing' AND lease_expires_at_ns <= ?));
`), attemptID, nextSeq, workerID, leaseExpNS, nowNS, resID, prevSeq, nowNS)
	if err != nil {
		return nil, fmt.Errorf("claim conversion attempt: update: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil || rows != 1 {
		return nil, nil
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("claim conversion attempt: commit: %w", err)
	}

	return &ConversionJob{
		ID:               resID,
		Token:            token,
		OriginalFilename: origName,
		FileSize:         fileSize,
		Status:           ConversionStatusProcessing,
		SourceObjectKey:  srcKey,
		AttemptID:        attemptID,
		AttemptSeq:       nextSeq,
		WorkerID:         workerID,
		LeaseExpiresAt:   time.Unix(0, leaseExpNS).UTC(),
		CreatedAt:        time.Unix(0, createdNS).UTC(),
		UpdatedAt:        time.Unix(0, nowNS).UTC(),
		ExpiresAt:        time.Unix(0, expiresNS).UTC(),
	}, nil
}

// CompleteConversionAttempt atomically fences on (workerID, attemptID, attemptSeq),
// publishes CONVERSION_RESULT as AVAILABLE, marks the conversion completed, and THEN
// marks CONVERSION_SOURCE as DELETE_PENDING.
func (s *Store) CompleteConversionAttempt(ctx context.Context, jobID, workerID, attemptID string, attemptSeq int64, resultObjectKey string, now time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("complete conversion attempt: store is closed or nil")
	}
	nowNS := now.UTC().UnixNano()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("complete conversion attempt: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if s.dialect == "postgres" {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(22617, hashtext('conversion_queue'));"); err != nil {
			return fmt.Errorf("complete conversion attempt: acquire queue lock: %w", err)
		}
	}

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE conversions
SET status = 'completed',
    error_message = '',
    result_object_key = ?,
    lease_expires_at_ns = 0,
    updated_at_ns = ?
WHERE id = ?
  AND status = 'processing'
  AND worker_id = ?
  AND attempt_id = ?
  AND attempt_seq = ?
  AND expires_at_ns > ?;
`), resultObjectKey, nowNS, jobID, workerID, attemptID, attemptSeq, nowNS)
	if err != nil {
		return fmt.Errorf("complete conversion attempt: update conversion: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrConversionFenced
	}

	resArt, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, lease_expires_at_ns = 0, updated_at_ns = ?
WHERE object_key = ?
  AND owner_id = ?
  AND kind = ?
  AND state = ?
  AND operation_id = ?;
`), ArtifactStateAvailable, nowNS, resultObjectKey, jobID, ArtifactKindConversionResult, ArtifactStateStaging, attemptID)
	if err != nil {
		return fmt.Errorf("complete conversion attempt: publish result artifact: %w", err)
	}
	rowsArt, err := resArt.RowsAffected()
	if err != nil || rowsArt != 1 {
		return fmt.Errorf("%w: result artifact %q missing or fenced", ErrConversionFenced, resultObjectKey)
	}

	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, updated_at_ns = ?, next_retry_at_ns = ?
WHERE owner_id = ? AND kind = ? AND state = ?;
`), ArtifactStateDeletePending, nowNS, nowNS, jobID, ArtifactKindConversionSource, ArtifactStateAvailable); err != nil {
		return fmt.Errorf("complete conversion attempt: mark source delete_pending: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("complete conversion attempt: commit: %w", err)
	}
	return nil
}

// FailConversionAttempt atomically fences on (workerID, attemptID, attemptSeq),
// marks the conversion terminally failed, and marks CONVERSION_SOURCE as DELETE_PENDING.
func (s *Store) FailConversionAttempt(ctx context.Context, jobID, workerID, attemptID string, attemptSeq int64, errMsg string, now time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("fail conversion attempt: store is closed or nil")
	}
	nowNS := now.UTC().UnixNano()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("fail conversion attempt: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if s.dialect == "postgres" {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(22617, hashtext('conversion_queue'));"); err != nil {
			return fmt.Errorf("fail conversion attempt: acquire queue lock: %w", err)
		}
	}

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE conversions
SET status = 'failed',
    error_message = ?,
    lease_expires_at_ns = 0,
    updated_at_ns = ?
WHERE id = ?
  AND status = 'processing'
  AND worker_id = ?
  AND attempt_id = ?
  AND attempt_seq = ?;
`), errMsg, nowNS, jobID, workerID, attemptID, attemptSeq)
	if err != nil {
		return fmt.Errorf("fail conversion attempt: update conversion: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrConversionFenced
	}

	if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, updated_at_ns = ?, next_retry_at_ns = ?
WHERE owner_id = ? AND kind = ? AND state IN (?, ?);
`), ArtifactStateDeletePending, nowNS, nowNS, jobID, ArtifactKindConversionSource, ArtifactStateAvailable, ArtifactStateStaging); err != nil {
		return fmt.Errorf("fail conversion attempt: mark source delete_pending: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("fail conversion attempt: commit: %w", err)
	}
	return nil
}

// AuthorizeExpiredConversionsCleanup marks all artifacts for expired conversions as DELETE_PENDING
// and deletes the expired conversion rows atomically.
func (s *Store) AuthorizeExpiredConversionsCleanup(ctx context.Context, now time.Time) (int, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("cleanup expired conversions: store is closed or nil")
	}
	nowNS := now.UTC().UnixNano()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("cleanup expired conversions: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, s.rebind(`
SELECT id FROM conversions WHERE expires_at_ns <= ?;
`), nowNS)
	if err != nil {
		return 0, fmt.Errorf("cleanup expired conversions: query: %w", err)
	}
	var expiredIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		expiredIDs = append(expiredIDs, id)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(expiredIDs) == 0 {
		return 0, nil
	}

	for _, id := range expiredIDs {
		if _, err := tx.ExecContext(ctx, s.rebind(`
UPDATE document_artifacts
SET state = ?, updated_at_ns = ?, next_retry_at_ns = ?
WHERE owner_id = ? AND kind IN (?, ?) AND state IN (?, ?);
`), ArtifactStateDeletePending, nowNS, nowNS, id, ArtifactKindConversionSource, ArtifactKindConversionResult, ArtifactStateAvailable, ArtifactStateStaging); err != nil {
			return 0, fmt.Errorf("cleanup expired conversions: mark artifacts for %q: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM conversions WHERE id = ?;`), id); err != nil {
			return 0, fmt.Errorf("cleanup expired conversions: delete %q: %w", id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("cleanup expired conversions: commit: %w", err)
	}
	return len(expiredIDs), nil
}
