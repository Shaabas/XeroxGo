package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
)

const (
	storageOpTimeout        = 90 * time.Second
	stagingLeaseDuration    = 5 * time.Minute
	retentionCleanupInterval = 30 * time.Second
	deletionRetryBackoff    = 30 * time.Second
)

func (s *appServer) getObjectStore() (objectstore.Store, error) {
	if s == nil {
		return nil, objectstore.ErrConfigMissing
	}
	s.objStoreMu.Lock()
	defer s.objStoreMu.Unlock()
	if s.objStore != nil {
		return s.objStore, nil
	}
	if s.cfg != nil && s.cfg.devMode && strings.TrimSpace(s.cfg.jobsDir) != "" {
		ls, err := objectstore.NewLocalStore(filepath.Join(filepath.Dir(s.cfg.jobsDir), "dev_objectstore"))
		if err != nil {
			return nil, err
		}
		s.objStore = ls
		return ls, nil
	}
	return nil, objectstore.ErrConfigMissing
}

func (s *appServer) conversionWorkerID() string {
	if s != nil && strings.TrimSpace(s.workerID) != "" {
		return s.workerID
	}
	host, _ := os.Hostname()
	if host == "" {
		host = "worker"
	}
	return fmt.Sprintf("%s-%d", host, os.Getpid())
}

// computeFileSizeAndSHA256 streams a local file to compute its exact byte size and lowercase hex SHA-256.
func computeFileSizeAndSHA256(filePath string) (int64, string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, objectstore.MaxObjectSizeBytes+1))
	if err != nil {
		return 0, "", err
	}
	if n <= 0 {
		return 0, "", errors.New("file is empty")
	}
	if n > objectstore.MaxObjectSizeBytes {
		return 0, "", objectstore.ErrTooLarge
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// uploadVerifiedFileToStore streams a local file to objectstore and confirms durability via Head.
func uploadVerifiedFileToStore(ctx context.Context, objStore objectstore.Store, key, filePath, contentType string, expectedSize int64) error {
	if objStore == nil {
		return objectstore.ErrConfigMissing
	}
	if expectedSize <= 0 || expectedSize > objectstore.MaxObjectSizeBytes {
		return objectstore.ErrTooLarge
	}

	upCtx, cancel := context.WithTimeout(ctx, storageOpTimeout)
	defer cancel()

	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()

	if err := objStore.Put(upCtx, key, f, expectedSize, contentType); err != nil {
		return err
	}

	info, err := objStore.Head(upCtx, key)
	if err != nil {
		return fmt.Errorf("confirm uploaded object %q: %w", key, err)
	}
	if info.SizeBytes >= 0 && info.SizeBytes != expectedSize {
		return fmt.Errorf("uploaded object %q size mismatch: got %d, expected %d", key, info.SizeBytes, expectedSize)
	}
	return nil
}

// downloadObjectToTempFile streams an object from objectstore into a bounded temporary file,
// verifying size and optional SHA-256 checksum before returning the temp file path.
func downloadObjectToTempFile(ctx context.Context, objStore objectstore.Store, workDir, key string, expectedSize int64, expectedSHA string) (string, int64, error) {
	if objStore == nil {
		return "", 0, objectstore.ErrConfigMissing
	}
	dlCtx, cancel := context.WithTimeout(ctx, storageOpTimeout)
	defer cancel()

	rc, info, err := objStore.Get(dlCtx, key)
	if err != nil {
		return "", 0, err
	}
	defer rc.Close()

	if info.SizeBytes > objectstore.MaxObjectSizeBytes {
		return "", 0, objectstore.ErrTooLarge
	}

	tmp, err := os.CreateTemp(workDir, "art-*")
	if err != nil {
		return "", 0, err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		_ = tmp.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	mw := io.MultiWriter(tmp, h)
	written, err := io.Copy(mw, io.LimitReader(rc, objectstore.MaxObjectSizeBytes+1))
	if err != nil {
		return "", 0, err
	}
	if written <= 0 || written > objectstore.MaxObjectSizeBytes {
		return "", 0, objectstore.ErrTooLarge
	}
	if expectedSize > 0 && written != expectedSize {
		return "", 0, fmt.Errorf("artifact size mismatch: got %d, expected %d", written, expectedSize)
	}
	if info.SizeBytes > 0 && written != info.SizeBytes {
		return "", 0, fmt.Errorf("artifact stream size mismatch: got %d, header %d", written, info.SizeBytes)
	}
	if expectedSHA != "" {
		actualSHA := hex.EncodeToString(h.Sum(nil))
		if !strings.EqualFold(actualSHA, strings.TrimSpace(expectedSHA)) {
			return "", 0, fmt.Errorf("artifact checksum mismatch")
		}
	}
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}
	cleanup = false
	return tmpPath, written, nil
}

// serveVerifiedArtifact retrieves an object from private storage into a bounded temporary file,
// verifies complete size and SHA-256 before writing HTTP 200, and sets Cache-Control: private, no-store.
func (s *appServer) serveVerifiedArtifact(w http.ResponseWriter, r *http.Request, objKey string, expectedSize int64, expectedSHA string, contentDisposition string) {
	objStore, err := s.getObjectStore()
	if err != nil {
		http.Error(w, "document storage unavailable", http.StatusServiceUnavailable)
		return
	}

	workDir := s.cfg.jobsDir
	if strings.TrimSpace(workDir) == "" {
		workDir = os.TempDir()
	}
	_ = os.MkdirAll(workDir, 0700)

	tmpPath, sizeBytes, err := downloadObjectToTempFile(r.Context(), objStore, workDir, objKey, expectedSize, expectedSHA)
	if err != nil {
		if errors.Is(err, objectstore.ErrNotFound) {
			http.Error(w, "document artifact not found", http.StatusNotFound)
			return
		}
		log.Printf("[ARTIFACT] Failed to retrieve/verify %q: %v", objKey, err)
		http.Error(w, "artifact verification failed", http.StatusInternalServerError)
		return
	}
	defer os.Remove(tmpPath)

	f, err := os.Open(tmpPath)
	if err != nil {
		http.Error(w, "document artifact unavailable", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Length", strconv.FormatInt(sizeBytes, 10))
	if contentDisposition != "" {
		w.Header().Set("Content-Disposition", contentDisposition)
	}
	_, _ = io.Copy(w, f)
}

func (s *appServer) startRetentionCleanupWorker(ctx context.Context) {
	s.runRetentionAndReconciliationOnce(ctx)

	ticker := time.NewTicker(retentionCleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runRetentionAndReconciliationOnce(ctx)
		}
	}
}

func (s *appServer) runRetentionAndReconciliationOnce(ctx context.Context) {
	if s == nil || s.db == nil || ctx.Err() != nil {
		return
	}
	objStore, err := s.getObjectStore()
	if err != nil {
		return
	}
	now := time.Now().UTC()

	// 1. Mark expired conversion jobs and their artifacts DELETE_PENDING.
	if _, err := s.db.AuthorizeExpiredConversionsCleanup(ctx, now); err != nil {
		log.Printf("[RETENTION] expired conversions cleanup error: %v", err)
	}

	// 2. Re-evaluate candidate orders under order advisory lock (22616) using canonical retention predicate.
	candidates, err := s.db.ListCandidateOrdersForArtifactCleanup(ctx, now, 100)
	if err != nil {
		log.Printf("[RETENTION] list candidate orders error: %v", err)
	} else {
		for _, orderID := range candidates {
			if ctx.Err() != nil {
				return
			}
			if _, _, err := s.db.AuthorizeOrderArtifactDeletion(ctx, orderID, now); err != nil {
				log.Printf("[RETENTION] authorize deletion for order %s failed: %v", orderID, err)
			}
		}
	}

	// 3. Fence expired STAGING artifacts so stale uploads cannot publish and become eligible for deletion.
	expiredStaging, err := s.db.ListExpiredStagingArtifacts(ctx, now, 100)
	if err != nil {
		log.Printf("[RETENTION] list expired staging artifacts error: %v", err)
	} else {
		for _, art := range expiredStaging {
			if ctx.Err() != nil {
				return
			}
			if _, err := s.db.FenceExpiredStagingToDeletePending(ctx, art.ObjectKey, art.OperationID, now); err != nil {
				log.Printf("[RETENTION] fence staging %s failed: %v", art.ObjectKey, err)
			}
		}
	}

	// 4. Execute Storage deletions for all due DELETE_PENDING artifacts.
	due, err := s.db.ListArtifactsDueForDeletion(ctx, now, 100)
	if err != nil {
		log.Printf("[RETENTION] list due deletions error: %v", err)
	} else {
		for _, art := range due {
			if ctx.Err() != nil {
				return
			}
			delCtx, cancel := context.WithTimeout(ctx, storageOpTimeout)
			delErr := objStore.Delete(delCtx, art.ObjectKey)
			cancel()
			if delErr != nil {
				log.Printf("[RETENTION] delete object %s failed (will retry): %v", art.ObjectKey, delErr)
				_ = s.db.ScheduleArtifactDeletionRetry(ctx, art.ObjectKey, now.Add(deletionRetryBackoff), now)
				continue
			}
			if err := s.db.MarkArtifactDeleted(ctx, art.ObjectKey, now); err != nil {
				log.Printf("[RETENTION] mark deleted %s failed: %v", art.ObjectKey, err)
			}
		}
	}

	// 5. Reconcile storage objects against durable ownership to catch delayed PUTs after timeout/delete.
	s.reconcileDelayedStorageObjects(ctx, objStore, now)
}

func (s *appServer) reconcileDelayedStorageObjects(ctx context.Context, objStore objectstore.Store, now time.Time) {
	for _, prefix := range []string{"orders/", "conversions/"} {
		if ctx.Err() != nil {
			return
		}
		listCtx, cancel := context.WithTimeout(ctx, storageOpTimeout)
		objs, err := objStore.List(listCtx, prefix, 100, 0)
		cancel()
		if err != nil {
			continue
		}
		for _, obj := range objs {
			if ctx.Err() != nil {
				return
			}
			art, err := s.db.GetArtifact(ctx, obj.Key)
			if err != nil {
				continue
			}
			if art == nil || art.State == store.ArtifactStateDeleted {
				// Delayed PUT completed after deletion or without durable ownership -> remove it idempotently.
				delCtx, delCancel := context.WithTimeout(ctx, storageOpTimeout)
				_ = objStore.Delete(delCtx, obj.Key)
				delCancel()
				continue
			}
			if art.State == store.ArtifactStateStaging && !art.LeaseExpiresAt.IsZero() && !now.Before(art.LeaseExpiresAt) {
				if fenced, fErr := s.db.FenceExpiredStagingToDeletePending(ctx, art.ObjectKey, art.OperationID, now); fErr == nil && fenced {
					delCtx, delCancel := context.WithTimeout(ctx, storageOpTimeout)
					if dErr := objStore.Delete(delCtx, art.ObjectKey); dErr == nil {
						_ = s.db.MarkArtifactDeleted(ctx, art.ObjectKey, now)
					}
					delCancel()
				}
			}
		}
	}
}
