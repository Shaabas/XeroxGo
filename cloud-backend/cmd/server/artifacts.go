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
	storageOpTimeout         = 60 * time.Second
	stagingLeaseDuration     = 5 * time.Minute
	retentionCleanupInterval = 30 * time.Second
	deletionRetryBackoff     = 30 * time.Second
	reconcilePageSize        = 100
	maxReconcilePagesPerTick = 20
)

type reconcileCursor struct {
	prefix string
	offset int
}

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

func (s *appServer) getAssetsStore() (objectstore.Store, error) {
	if s == nil {
		return nil, objectstore.ErrConfigMissing
	}
	s.assetsStoreMu.Lock()
	defer s.assetsStoreMu.Unlock()
	if s.assetsStore != nil {
		return s.assetsStore, nil
	}
	if s.cfg != nil && s.cfg.devMode && strings.TrimSpace(s.cfg.jobsDir) != "" {
		ls, err := objectstore.NewLocalStore(filepath.Join(filepath.Dir(s.cfg.jobsDir), "dev_assets_objectstore"))
		if err != nil {
			return nil, err
		}
		s.assetsStore = ls
		return ls, nil
	}
	return nil, objectstore.ErrConfigMissing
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

// uploadVerifiedFileToStore streams a local file to objectstore and requires meaningful Head
// size confirmation (known positive size matching expectedSize).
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
	if info.SizeBytes <= 0 || info.SizeBytes != expectedSize {
		return fmt.Errorf("uploaded object %q unverified size: got %d, expected %d", key, info.SizeBytes, expectedSize)
	}
	return nil
}

var errArtifactIntegrity = errors.New("artifact integrity check failed")

// downloadObjectToTempFile streams an object from objectstore into a bounded temporary file,
// verifying size and optional SHA-256 checksum before returning the temp file path.
func downloadObjectToTempFile(ctx context.Context, objStore objectstore.Store, workDir, key string, expectedSize int64, expectedSHA string) (string, int64, error) {
	if objStore == nil {
		return "", 0, objectstore.ErrConfigMissing
	}
	if !objectstore.IsDocumentKey(key) {
		return "", 0, objectstore.ErrInvalidKey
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
		return "", 0, fmt.Errorf("%w: size mismatch: got %d, expected %d", errArtifactIntegrity, written, expectedSize)
	}
	if info.SizeBytes > 0 && written != info.SizeBytes {
		return "", 0, fmt.Errorf("%w: stream size mismatch: got %d, header %d", errArtifactIntegrity, written, info.SizeBytes)
	}
	if expectedSHA != "" {
		actualSHA := hex.EncodeToString(h.Sum(nil))
		if !strings.EqualFold(actualSHA, strings.TrimSpace(expectedSHA)) {
			return "", 0, fmt.Errorf("%w: checksum mismatch", errArtifactIntegrity)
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
	if !objectstore.IsDocumentKey(objKey) {
		http.Error(w, "invalid document artifact key", http.StatusBadRequest)
		return
	}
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

const defaultRetentionCycleBudget = 30 * time.Second

func (s *appServer) getRetentionCycleBudget() time.Duration {
	if s != nil && s.retentionCycleBudget > 0 {
		return s.retentionCycleBudget
	}
	return defaultRetentionCycleBudget
}

func (s *appServer) runRetentionAndReconciliationOnce(ctx context.Context) {
	if s == nil || s.db == nil || ctx.Err() != nil {
		return
	}
	objStore, docErr := s.getObjectStore()
	assetsStore, assetsErr := s.getAssetsStore()
	if docErr != nil && assetsErr != nil {
		return
	}

	totalBudget := s.getRetentionCycleBudget()
	docBudget := totalBudget
	assetBudget := time.Duration(0)
	if assetsErr == nil && assetsStore != nil {
		if docErr == nil && objStore != nil {
			docBudget = (totalBudget * 3) / 4
			assetBudget = totalBudget - docBudget
			if docBudget < 50*time.Millisecond {
				docBudget = 50 * time.Millisecond
			}
			if assetBudget < 50*time.Millisecond {
				assetBudget = 50 * time.Millisecond
			}
		} else {
			assetBudget = totalBudget
		}
	}

	if docErr == nil && objStore != nil {
		docCtx, docCancel := context.WithTimeout(ctx, docBudget)
		s.runDocumentCleanupPhase(ctx, docCtx, objStore)
		docCancel()
	}

	if assetsErr == nil && assetsStore != nil && ctx.Err() == nil {
		assetCtx, assetCancel := context.WithTimeout(ctx, assetBudget)
		s.runAssetCleanupPhase(ctx, assetCtx, assetsStore)
		assetCancel()
	}
}

func (s *appServer) runDocumentCleanupPhase(parentCtx, cycleCtx context.Context, objStore objectstore.Store) {
	now := s.nowUTC()

	// 1. Mark expired conversion jobs and their artifacts DELETE_PENDING.
	if _, err := s.db.AuthorizeExpiredConversionsCleanup(cycleCtx, now); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		log.Printf("[RETENTION] expired conversions cleanup error: %v", err)
	}
	if cycleCtx.Err() != nil {
		return
	}

	if err := s.db.AuthorizeDraftSourcePDFCleanup(cycleCtx, now); err != nil && cycleCtx.Err() == nil {
		log.Printf("[RETENTION] expired draft source PDF cleanup: %v", err)
	}

	// 2. Re-evaluate candidate orders under order advisory lock (22616) using canonical retention predicate.
	candidates, err := s.db.ListCandidateOrdersForArtifactCleanup(cycleCtx, now, 100)
	if err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("[RETENTION] list candidate orders error: %v", err)
		}
	} else {
		for _, orderID := range candidates {
			if cycleCtx.Err() != nil {
				return
			}
			if _, _, err := s.db.AuthorizeOrderArtifactDeletion(cycleCtx, orderID, s.nowUTC()); err != nil && !errors.Is(err, context.DeadlineExceeded) {
				log.Printf("[RETENTION] authorize deletion for order %s failed: %v", orderID, err)
			}
		}
	}
	if cycleCtx.Err() != nil {
		return
	}

	// 3. Fence expired document STAGING artifacts so stale uploads cannot publish and become eligible for deletion.
	expiredStaging, err := s.db.ListExpiredDocumentStagingArtifacts(cycleCtx, s.nowUTC(), 100)
	if err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("[RETENTION] list expired staging artifacts error: %v", err)
		}
	} else {
		for _, art := range expiredStaging {
			if cycleCtx.Err() != nil {
				return
			}
			if _, err := s.db.FenceExpiredStagingToDeletePending(cycleCtx, art.ObjectKey, art.OperationID, s.nowUTC()); err != nil && !errors.Is(err, context.DeadlineExceeded) {
				log.Printf("[RETENTION] fence staging %s failed: %v", art.ObjectKey, err)
			}
		}
	}
	if cycleCtx.Err() != nil {
		return
	}

	// 4. Execute Storage deletions for all due DELETE_PENDING document artifacts.
	dueDocs, err := s.db.ListDocumentArtifactsDueForDeletion(cycleCtx, s.nowUTC(), 100)
	if err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("[RETENTION] list due document deletions error: %v", err)
		}
	} else {
		s.deletePendingArtifactsInBucket(parentCtx, cycleCtx, objStore, dueDocs, objectstore.IsDocumentKey)
	}
	if cycleCtx.Err() != nil {
		return
	}

	// 5. Expire stale customer drafts and delete expired/revoked/failed draft attempts whose cleanup horizon elapsed.
	if _, err := s.db.ExpireStaleCustomerDrafts(cycleCtx, time.Time{}); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		log.Printf("[RETENTION] expire customer drafts error: %v", err)
	}
	if cycleCtx.Err() != nil {
		return
	}
	dueDrafts, err := s.db.ListDraftAttemptsDueForCleanup(cycleCtx, s.nowUTC(), 100)
	if err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("[RETENTION] list due draft attempt deletions error: %v", err)
		}
	} else {
		s.deletePendingDraftAttempts(parentCtx, cycleCtx, objStore, dueDrafts)
	}
	if cycleCtx.Err() != nil {
		return
	}

	// 6. Bounded nested-folder + paginated storage reconciliation for documents bucket.
	s.reconcileMu.Lock()
	if len(s.reconcileQueue) == 0 {
		s.reconcileQueue = []reconcileCursor{
			{prefix: "orders", offset: 0},
			{prefix: "conversions", offset: 0},
			{prefix: "drafts", offset: 0},
		}
	}
	s.reconcileBucketQueue(cycleCtx, objStore, &s.reconcileQueue, maxReconcilePagesPerTick, objectstore.IsDocumentKey, s.nowUTC())
	s.reconcileMu.Unlock()
}

func (s *appServer) runAssetCleanupPhase(parentCtx, cycleCtx context.Context, assetsStore objectstore.Store) {
	// 1. Fence expired AD_IMAGE STAGING artifacts independently of document store availability.
	expiredAdStaging, err := s.db.ListExpiredAdStagingArtifacts(cycleCtx, s.nowUTC(), 100)
	if err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("[RETENTION] list expired ad staging artifacts error: %v", err)
		}
	} else {
		for _, art := range expiredAdStaging {
			if cycleCtx.Err() != nil {
				return
			}
			if _, err := s.db.FenceExpiredStagingToDeletePending(cycleCtx, art.ObjectKey, art.OperationID, s.nowUTC()); err != nil && !errors.Is(err, context.DeadlineExceeded) {
				log.Printf("[RETENTION] fence ad staging %s failed: %v", art.ObjectKey, err)
			}
		}
	}
	if cycleCtx.Err() != nil {
		return
	}

	// 2. Mark abandoned AD_IMAGE artifacts (unattached >= 1h after publication) DELETE_PENDING.
	if _, err := s.db.AuthorizeAbandonedAdImagesCleanup(cycleCtx, s.nowUTC(), 100); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		log.Printf("[RETENTION] abandoned ad images cleanup error: %v", err)
	}
	if cycleCtx.Err() != nil {
		return
	}

	// 3. Execute Storage deletions for all due DELETE_PENDING AD_IMAGE artifacts.
	dueAds, err := s.db.ListAdArtifactsDueForDeletion(cycleCtx, s.nowUTC(), 100)
	if err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("[RETENTION] list due ad deletions error: %v", err)
		}
	} else {
		s.deletePendingArtifactsInBucket(parentCtx, cycleCtx, assetsStore, dueAds, objectstore.IsAssetKey)
	}
	if cycleCtx.Err() != nil {
		return
	}

	// 3. Bounded storage reconciliation for assets bucket.
	s.reconcileMu.Lock()
	if len(s.reconcileAssetsQueue) == 0 {
		s.reconcileAssetsQueue = []reconcileCursor{
			{prefix: "ads", offset: 0},
		}
	}
	s.reconcileBucketQueue(cycleCtx, assetsStore, &s.reconcileAssetsQueue, maxReconcilePagesPerTick, objectstore.IsAssetKey, s.nowUTC())
	s.reconcileMu.Unlock()
}

func (s *appServer) deletePendingDraftAttempts(parentCtx, cycleCtx context.Context, targetStore objectstore.Store, due []store.DraftUploadAttempt) {
	for _, att := range due {
		if cycleCtx.Err() != nil {
			return
		}
		if !strings.HasPrefix(att.ObjectKey, "drafts/") {
			continue
		}
		// Re-verify under authoritative state so stale cleanup candidates never delete transferred artifacts.
		currentAtt, attErr := s.db.GetDraftAttemptByObjectKey(cycleCtx, att.ObjectKey)
		if attErr != nil || (currentAtt != nil && currentAtt.State == store.DraftAttemptStateTransferred) {
			continue
		}
		if art, artErr := s.db.GetArtifact(cycleCtx, att.ObjectKey); artErr != nil || (art != nil && art.State != store.ArtifactStateDeleted) {
			continue
		}
		delCtx, cancel := context.WithTimeout(cycleCtx, storageOpTimeout)
		delErr := targetStore.Delete(delCtx, att.ObjectKey)
		cancel()
		if delErr != nil {
			failAt := s.nowUTC()
			log.Printf("[RETENTION] delete draft object %s failed (will retry): %v", att.ObjectKey, delErr)
			retryCtx, retryCancel := context.WithTimeout(parentCtx, 5*time.Second)
			_ = s.db.ScheduleDraftAttemptCleanupRetry(retryCtx, att.AttemptID, failAt.Add(deletionRetryBackoff), failAt)
			retryCancel()
			continue
		}
		markCtx, markCancel := context.WithTimeout(parentCtx, 5*time.Second)
		if err := s.db.MarkDraftAttemptDeleted(markCtx, att.AttemptID, time.Time{}); err != nil {
			log.Printf("[RETENTION] mark draft attempt deleted %s failed: %v", att.AttemptID, err)
		}
		markCancel()
	}
}

func (s *appServer) deletePendingArtifactsInBucket(parentCtx, cycleCtx context.Context, targetStore objectstore.Store, due []store.DocumentArtifact, keyAllowed func(string) bool) {
	for _, art := range due {
		if cycleCtx.Err() != nil {
			return
		}
		if !keyAllowed(art.ObjectKey) {
			continue
		}
		if strings.HasPrefix(art.ObjectKey, "drafts/") {
			if att, attErr := s.db.GetDraftAttemptByObjectKey(cycleCtx, art.ObjectKey); attErr != nil || (att != nil && att.State == store.DraftAttemptStateTransferred && s.nowUTC().Before(att.CleanupHorizonAt)) {
				continue
			}
		}
		delCtx, cancel := context.WithTimeout(cycleCtx, storageOpTimeout)
		delErr := targetStore.Delete(delCtx, art.ObjectKey)
		cancel()
		if delErr != nil {
			failAt := s.nowUTC()
			log.Printf("[RETENTION] delete object %s failed (will retry): %v", art.ObjectKey, delErr)
			retryCtx, retryCancel := context.WithTimeout(parentCtx, 5*time.Second)
			_ = s.db.ScheduleArtifactDeletionRetry(retryCtx, art.ObjectKey, failAt.Add(deletionRetryBackoff), failAt)
			retryCancel()
			continue
		}
		markCtx, markCancel := context.WithTimeout(parentCtx, 5*time.Second)
		if err := s.db.MarkArtifactDeleted(markCtx, art.ObjectKey, s.nowUTC()); err != nil {
			log.Printf("[RETENTION] mark deleted %s failed: %v", art.ObjectKey, err)
		}
		markCancel()
	}
}

func (s *appServer) reconcileBucketQueue(ctx context.Context, targetStore objectstore.Store, queue *[]reconcileCursor, pageBudget int, keyAllowed func(string) bool, now time.Time) {
	pagesProcessed := 0
	for len(*queue) > 0 && pagesProcessed < pageBudget {
		if ctx.Err() != nil {
			return
		}
		cur := (*queue)[0]
		*queue = (*queue)[1:]

		listCtx, cancel := context.WithTimeout(ctx, storageOpTimeout)
		entries, err := targetStore.List(listCtx, cur.prefix, reconcilePageSize, cur.offset)
		cancel()
		pagesProcessed++
		if err != nil {
			// Push failed cursor to back so other prefixes are not starved.
			*queue = append(*queue, cur)
			continue
		}

		// If a full page was returned, enqueue the next page at the back for bounded progress.
		if len(entries) == reconcilePageSize {
			*queue = append(*queue, reconcileCursor{
				prefix: cur.prefix,
				offset: cur.offset + len(entries),
			})
		}

		for _, entry := range entries {
			if ctx.Err() != nil {
				return
			}
			if entry.IsFolder {
				*queue = append(*queue, reconcileCursor{
					prefix: entry.Key,
					offset: 0,
				})
				continue
			}
			if !keyAllowed(entry.Key) {
				continue
			}
			if strings.HasPrefix(entry.Key, "drafts/") {
				att, attErr := s.db.GetDraftAttemptByObjectKey(ctx, entry.Key)
				if attErr != nil {
					continue
				}
				if att != nil && att.State != store.DraftAttemptStateTransferred {
					if !now.Before(att.CleanupHorizonAt) &&
						(att.State == store.DraftDocStateDeleted ||
							att.State == store.DraftDocStateRevoked ||
							att.State == store.DraftDocStateFailed ||
							att.State == store.DraftDocStateExpired) {
						delCtx, delCancel := context.WithTimeout(ctx, storageOpTimeout)
						if dErr := targetStore.Delete(delCtx, entry.Key); dErr == nil {
							_ = s.db.MarkDraftAttemptDeleted(ctx, att.AttemptID, time.Time{})
						}
						delCancel()
					}
					continue
				}
				if att != nil && att.State == store.DraftAttemptStateTransferred && now.Before(att.CleanupHorizonAt) {
					continue
				}
				// Transferred (after horizon) or unindexed objects under drafts/ fall through to document_artifacts governance.
			}
			art, err := s.db.GetArtifact(ctx, entry.Key)
			if err != nil {
				continue
			}
			if art == nil || art.State == store.ArtifactStateDeleted {
				delCtx, delCancel := context.WithTimeout(ctx, storageOpTimeout)
				_ = targetStore.Delete(delCtx, entry.Key)
				delCancel()
				continue
			}
			if art.State == store.ArtifactStateStaging && !art.LeaseExpiresAt.IsZero() && !now.Before(art.LeaseExpiresAt) {
				if fenced, fErr := s.db.FenceExpiredStagingToDeletePending(ctx, art.ObjectKey, art.OperationID, now); fErr == nil && fenced {
					delCtx, delCancel := context.WithTimeout(ctx, storageOpTimeout)
					if dErr := targetStore.Delete(delCtx, art.ObjectKey); dErr == nil {
						_ = s.db.MarkArtifactDeleted(ctx, art.ObjectKey, now)
					}
					delCancel()
				}
			}
		}
	}
}
