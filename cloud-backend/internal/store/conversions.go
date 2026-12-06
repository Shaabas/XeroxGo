package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ConversionStatus represents the lifecycle state of an asynchronous conversion job.
type ConversionStatus string

const (
	ConversionStatusQueued     ConversionStatus = "queued"
	ConversionStatusProcessing ConversionStatus = "processing"
	ConversionStatusCompleted  ConversionStatus = "completed"
	ConversionStatusFailed     ConversionStatus = "failed"
)

var ErrConversionFenced = errors.New("conversion attempt fenced or already finalized")

// IsValidConversionStatus validates whether status string is an accepted ConversionStatus.
func IsValidConversionStatus(s ConversionStatus) bool {
	switch s {
	case ConversionStatusQueued, ConversionStatusProcessing, ConversionStatusCompleted, ConversionStatusFailed:
		return true
	default:
		return false
	}
}

// ConversionJob encapsulates the state and durable artifact references of a conversion job.
type ConversionJob struct {
	ID               string           `json:"job_id"`
	Token            string           `json:"token,omitempty"`
	OriginalFilename string           `json:"original_filename"`
	FileSize         int64            `json:"file_size"`
	Status           ConversionStatus `json:"status"`
	ErrorMessage     string           `json:"error_message,omitempty"`
	SourceObjectKey  string           `json:"-"`
	ResultObjectKey  string           `json:"-"`
	AttemptID        string           `json:"-"`
	LeaseExpiresAt   time.Time        `json:"-"`
	CreatedAt        time.Time        `json:"created_at"`
	UpdatedAt        time.Time        `json:"updated_at"`
	ExpiresAt        time.Time        `json:"expires_at"`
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
	source_object_key, result_object_key, attempt_id, lease_expires_at_ns,
	created_at_ns, updated_at_ns, expires_at_ns
) VALUES (?, ?, ?, ?, ?, '', ?, '', '', 0, ?, ?, ?);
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

// GetConversion retrieves a conversion job by its ID. Returns (nil, nil) if not found.
func (s *Store) GetConversion(ctx context.Context, id string) (*ConversionJob, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("get conversion: store is closed or nil")
	}
	if ctx == nil || ctx.Err() != nil {
		return nil, fmt.Errorf("get conversion: invalid context")
	}
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("get conversion: id cannot be empty")
	}

	row := s.db.QueryRowContext(ctx, s.rebind(`
SELECT id, token, original_filename, file_size, status, error_message,
       source_object_key, result_object_key, attempt_id, lease_expires_at_ns,
       created_at_ns, updated_at_ns, expires_at_ns
FROM conversions
WHERE id = ?;
`), id)

	var (
		resID, token, origName, statusStr, errMsg, srcKey, resKey, attemptID string
		fileSize, leaseNS, createdNS, updatedNS, expiresNS                   int64
	)
	if err := row.Scan(
		&resID, &token, &origName, &fileSize, &statusStr, &errMsg,
		&srcKey, &resKey, &attemptID, &leaseNS, &createdNS, &updatedNS, &expiresNS,
	); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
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
		SourceObjectKey:  srcKey,
		ResultObjectKey:  resKey,
		AttemptID:        attemptID,
		LeaseExpiresAt:   leaseAt,
		CreatedAt:        time.Unix(0, createdNS).UTC(),
		UpdatedAt:        time.Unix(0, updatedNS).UTC(),
		ExpiresAt:        time.Unix(0, expiresNS).UTC(),
	}, nil
}

// ClaimNextConversionAttempt enforces sequential (concurrency=1) conversion execution across
// overlapping workers/processes using database-backed leases and unique attempt_id fencing.
func (s *Store) ClaimNextConversionAttempt(ctx context.Context, attemptID string, leaseDuration time.Duration, now time.Time) (*ConversionJob, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("claim conversion attempt: store is closed or nil")
	}
	if ctx == nil || ctx.Err() != nil {
		return nil, fmt.Errorf("claim conversion attempt: invalid context")
	}
	if strings.TrimSpace(attemptID) == "" {
		return nil, fmt.Errorf("claim conversion attempt: attemptID is required")
	}
	if leaseDuration <= 0 {
		leaseDuration = 4 * time.Minute
	}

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

	now = s.authoritativeNow(now)
	nowNS := now.UTC().UnixNano()
	leaseExpNS := now.UTC().Add(leaseDuration).UnixNano()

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
SELECT id, token, original_filename, file_size, source_object_key, attempt_id, created_at_ns, expires_at_ns
FROM conversions
WHERE expires_at_ns > ?
  AND (status = 'queued' OR (status = 'processing' AND lease_expires_at_ns <= ?))
ORDER BY created_at_ns ASC, id ASC
LIMIT 1;
`), nowNS, nowNS)

	var (
		resID, token, origName, srcKey, prevAttemptID string
		fileSize, createdNS, expiresNS                int64
	)
	if err := row.Scan(&resID, &token, &origName, &fileSize, &srcKey, &prevAttemptID, &createdNS, &expiresNS); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("claim conversion attempt: scan: %w", err)
	}

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE conversions
SET status = 'processing',
    attempt_id = ?,
    lease_expires_at_ns = ?,
    updated_at_ns = ?
WHERE id = ?
  AND attempt_id = ?
  AND (status = 'queued' OR (status = 'processing' AND lease_expires_at_ns <= ?));
`), attemptID, leaseExpNS, nowNS, resID, prevAttemptID, nowNS)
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
		LeaseExpiresAt:   time.Unix(0, leaseExpNS).UTC(),
		CreatedAt:        time.Unix(0, createdNS).UTC(),
		UpdatedAt:        time.Unix(0, nowNS).UTC(),
		ExpiresAt:        time.Unix(0, expiresNS).UTC(),
	}, nil
}

// CompleteConversionAttempt atomically requires current unexpired attempt_id ownership,
// publishes CONVERSION_RESULT as AVAILABLE, marks the conversion completed, and THEN
// marks CONVERSION_SOURCE as DELETE_PENDING.
func (s *Store) CompleteConversionAttempt(ctx context.Context, jobID, attemptID, resultObjectKey string, now time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("complete conversion attempt: store is closed or nil")
	}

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
	now = s.authoritativeNow(now)
	nowNS := now.UTC().UnixNano()

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE conversions
SET status = 'completed',
    error_message = '',
    result_object_key = ?,
    lease_expires_at_ns = 0,
    updated_at_ns = ?
WHERE id = ?
  AND status = 'processing'
  AND attempt_id = ?
  AND lease_expires_at_ns > ?
  AND expires_at_ns > ?;
`), resultObjectKey, nowNS, jobID, attemptID, nowNS, nowNS)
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

// FailConversionAttempt atomically requires current unexpired attempt_id ownership,
// marks the conversion terminally failed, and marks CONVERSION_SOURCE as DELETE_PENDING.
func (s *Store) FailConversionAttempt(ctx context.Context, jobID, attemptID, errMsg string, now time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("fail conversion attempt: store is closed or nil")
	}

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
	now = s.authoritativeNow(now)
	nowNS := now.UTC().UnixNano()

	res, err := tx.ExecContext(ctx, s.rebind(`
UPDATE conversions
SET status = 'failed',
    error_message = ?,
    lease_expires_at_ns = 0,
    updated_at_ns = ?
WHERE id = ?
  AND status = 'processing'
  AND attempt_id = ?
  AND lease_expires_at_ns > ?;
`), errMsg, nowNS, jobID, attemptID, nowNS)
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

// AuthorizeExpiredConversionsCleanup serializes under conversion_queue lock (22617),
// locks expired conversion rows in deterministic ID order, marks their artifacts DELETE_PENDING,
// and deletes the expired conversion records atomically.
func (s *Store) AuthorizeExpiredConversionsCleanup(ctx context.Context, now time.Time) (int, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("cleanup expired conversions: store is closed or nil")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("cleanup expired conversions: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if s.dialect == "postgres" {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(22617, hashtext('conversion_queue'));"); err != nil {
			return 0, fmt.Errorf("cleanup expired conversions: acquire queue lock: %w", err)
		}
	}
	now = s.authoritativeNow(now)
	nowNS := now.UTC().UnixNano()

	q := `SELECT id FROM conversions WHERE expires_at_ns <= ? ORDER BY id ASC`
	if s.dialect == "postgres" {
		q += ` FOR UPDATE`
	}
	q += `;`

	rows, err := tx.QueryContext(ctx, s.rebind(q), nowNS)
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
