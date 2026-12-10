package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/pdf"
	"xeroxgo/cloud-backend/internal/store"
)

const conversionLeaseDuration = 4 * time.Minute

// handleCreateConversion accepts an uploaded Office document, text file, or image,
// durably uploads and registers the source artifact, and queues the conversion job before returning HTTP 202.
func (s *appServer) handleCreateConversion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := parseDocumentMultipartRequest(w, r); err != nil {
		http.Error(w, "file exceeds 50 MB limit or request malformed", http.StatusRequestEntityTooLarge)
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	kioskID := strings.TrimSpace(r.URL.Query().Get("kiosk_id"))
	if kioskID == "" {
		kioskID = strings.TrimSpace(r.FormValue("kiosk_id"))
	}
	if kioskID == "" {
		kioskID = strings.TrimSpace(r.Header.Get("X-Kiosk-ID"))
	}
	if kioskID != "" || !s.cfg.devMode {
		if condErr := s.checkPreparationPrinterCondition(r.Context(), kioskID); condErr != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": "service is temporarily unavailable",
				"code":  "SERVICE_UNAVAILABLE",
			})
			return
		}
	}

	objStore, err := s.getObjectStore()
	if err != nil {
		http.Error(w, "document storage unavailable", http.StatusServiceUnavailable)
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "missing file field", http.StatusBadRequest)
		return
	}
	defer file.Close()

	if header != nil && header.Size > maxDocumentSizeBytes {
		http.Error(w, "document exceeds 50 MB limit", http.StatusRequestEntityTooLarge)
		return
	}

	filename := header.Filename
	if !pdf.IsSupportedFormat(filename) {
		http.Error(w, fmt.Sprintf("unsupported file format %q: only PDF, Office documents (DOCX, PPTX, XLSX), and Images (JPG, PNG) are supported", filepath.Ext(filename)), http.StatusBadRequest)
		return
	}

	jobHex, err := randomHex(12)
	if err != nil {
		http.Error(w, "failed to generate job ID", http.StatusInternalServerError)
		return
	}
	jobID := "conv_" + jobHex

	tokenHex, err := randomHex(16)
	if err != nil {
		http.Error(w, "failed to generate token", http.StatusInternalServerError)
		return
	}
	token := "tok_" + tokenHex

	opHex, err := randomHex(16)
	if err != nil {
		http.Error(w, "failed to generate operation ID", http.StatusInternalServerError)
		return
	}
	operationID := "op_" + opHex

	sourceKey, err := objectstore.ConversionSourceObjectKey(jobID)
	if err != nil {
		http.Error(w, "failed to construct object key", http.StatusInternalServerError)
		return
	}

	tmpRoot := s.cfg.jobsDir
	if strings.TrimSpace(tmpRoot) == "" {
		tmpRoot = os.TempDir()
	}
	if err := os.MkdirAll(tmpRoot, 0700); err != nil {
		http.Error(w, "failed to prepare workspace", http.StatusInternalServerError)
		return
	}
	tmpWorkDir, err := os.MkdirTemp(tmpRoot, "conv_up_*")
	if err != nil {
		http.Error(w, "failed to create isolated workspace", http.StatusInternalServerError)
		return
	}
	defer os.RemoveAll(tmpWorkDir)

	srcTmpPath := filepath.Join(tmpWorkDir, "source")
	outFile, err := os.OpenFile(srcTmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		http.Error(w, "failed to create staging file", http.StatusInternalServerError)
		return
	}
	written, err := io.Copy(outFile, io.LimitReader(file, maxDocumentSizeBytes+1))
	_ = outFile.Close()
	if err != nil {
		http.Error(w, "failed to save uploaded file", http.StatusInternalServerError)
		return
	}
	if written <= 0 || written > maxDocumentSizeBytes {
		http.Error(w, "document exceeds 50 MB limit", http.StatusRequestEntityTooLarge)
		return
	}

	sizeBytes, shaHex, err := computeFileSizeAndSHA256(srcTmpPath)
	if err != nil {
		http.Error(w, "failed to hash uploaded file", http.StatusInternalServerError)
		return
	}

	stagingLease := time.Now().UTC().Add(stagingLeaseDuration)
	if err := s.db.StageArtifact(r.Context(), store.DocumentArtifact{
		ObjectKey:      sourceKey,
		Kind:           store.ArtifactKindConversionSource,
		OwnerID:        jobID,
		SizeBytes:      sizeBytes,
		SHA256Checksum: shaHex,
		OperationID:    operationID,
		LeaseExpiresAt: stagingLease,
	}); err != nil {
		http.Error(w, "failed to stage conversion artifact", http.StatusInternalServerError)
		return
	}

	fenceSource := func() {
		_, _ = s.db.AbortStagingToDeletePending(context.Background(), sourceKey, operationID, time.Now().UTC())
	}

	if err := uploadVerifiedFileToStore(r.Context(), objStore, sourceKey, srcTmpPath, "application/octet-stream", sizeBytes); err != nil {
		fenceSource()
		log.Printf("[CONVERSION] Failed to upload source %s: %v", sourceKey, err)
		http.Error(w, "failed to persist uploaded file", http.StatusBadGateway)
		return
	}

	now := time.Now().UTC()
	job := store.ConversionJob{
		ID:               jobID,
		Token:            token,
		OriginalFilename: filename,
		FileSize:         sizeBytes,
		Status:           store.ConversionStatusQueued,
		SourceObjectKey:  sourceKey,
		CreatedAt:        now,
		UpdatedAt:        now,
		ExpiresAt:        now.Add(1 * time.Hour),
	}

	if err := s.db.CreateConversionWithArtifact(r.Context(), job, operationID); err != nil {
		fenceSource()
		http.Error(w, "failed to register conversion job", http.StatusInternalServerError)
		return
	}

	// Wake up conversion background worker
	select {
	case s.convWake <- struct{}{}:
	default:
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"job_id":            jobID,
		"token":             token,
		"status":            string(store.ConversionStatusQueued),
		"original_filename": filename,
		"file_size":         sizeBytes,
		"poll_url":          fmt.Sprintf("/api/conversions/%s?token=%s", jobID, token),
		"created_at":        now.Format(time.RFC3339),
	})
}

// handleConversionRoutes dispatches GET /api/conversions/{id} and GET /api/conversions/{id}/pdf
func (s *appServer) handleConversionRoutes(w http.ResponseWriter, r *http.Request) {
	prefix := "/api/conversions/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}

	sub := strings.TrimPrefix(r.URL.Path, prefix)
	sub = strings.TrimSpace(sub)
	if sub == "" {
		if r.Method == http.MethodPost {
			s.handleCreateConversion(w, r)
			return
		}
		http.Error(w, "conversion ID required", http.StatusBadRequest)
		return
	}

	if strings.HasSuffix(sub, "/pdf") {
		jobID := strings.TrimSuffix(sub, "/pdf")
		s.handleDownloadConvertedPDF(w, r, jobID)
		return
	}

	s.handleGetConversion(w, r, sub)
}

func extractAuthToken(r *http.Request) string {
	if token := r.URL.Query().Get("token"); token != "" {
		return token
	}
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimPrefix(auth, "Bearer ")
	}
	return ""
}

// handleGetConversion reports the current status of a conversion job.
func (s *appServer) handleGetConversion(w http.ResponseWriter, r *http.Request, jobID string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	token := extractAuthToken(r)
	if token == "" {
		http.Error(w, "missing conversion token", http.StatusUnauthorized)
		return
	}

	job, err := s.db.GetConversion(r.Context(), jobID)
	if err != nil {
		http.Error(w, "database query error", http.StatusInternalServerError)
		return
	}
	if job == nil {
		http.Error(w, "conversion job not found", http.StatusNotFound)
		return
	}

	if subtle.ConstantTimeCompare([]byte(job.Token), []byte(token)) != 1 {
		http.Error(w, "invalid conversion token", http.StatusForbidden)
		return
	}

	if !s.nowUTC().Before(job.ExpiresAt) {
		http.Error(w, "conversion job expired", http.StatusNotFound)
		return
	}

	resp := map[string]interface{}{
		"job_id":            job.ID,
		"status":            string(job.Status),
		"original_filename": job.OriginalFilename,
		"file_size":         job.FileSize,
		"created_at":        job.CreatedAt.Format(time.RFC3339),
		"updated_at":        job.UpdatedAt.Format(time.RFC3339),
	}

	if job.Status == store.ConversionStatusCompleted {
		resp["download_url"] = fmt.Sprintf("/api/conversions/%s/pdf?token=%s", job.ID, job.Token)
	}
	if job.Status == store.ConversionStatusFailed {
		resp["error_message"] = job.ErrorMessage
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleDownloadConvertedPDF serves the converted PDF artifact after completion from private storage.
func (s *appServer) handleDownloadConvertedPDF(w http.ResponseWriter, r *http.Request, jobID string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	token := extractAuthToken(r)
	if token == "" {
		http.Error(w, "missing conversion token", http.StatusUnauthorized)
		return
	}

	job, err := s.db.GetConversion(r.Context(), jobID)
	if err != nil {
		http.Error(w, "database query error", http.StatusInternalServerError)
		return
	}
	if job == nil {
		http.Error(w, "conversion job not found", http.StatusNotFound)
		return
	}

	if subtle.ConstantTimeCompare([]byte(job.Token), []byte(token)) != 1 {
		http.Error(w, "invalid conversion token", http.StatusForbidden)
		return
	}

	if !s.nowUTC().Before(job.ExpiresAt) {
		http.Error(w, "conversion job expired", http.StatusNotFound)
		return
	}

	if job.Status != store.ConversionStatusCompleted || strings.TrimSpace(job.ResultObjectKey) == "" {
		http.Error(w, fmt.Sprintf("conversion not completed (current status: %s)", job.Status), http.StatusBadRequest)
		return
	}

	art, err := s.db.GetArtifact(r.Context(), job.ResultObjectKey)
	if err != nil || art == nil || art.State != store.ArtifactStateAvailable || art.OwnerID != job.ID {
		http.Error(w, "converted PDF artifact not found", http.StatusNotFound)
		return
	}

	cleanName := filepath.Base(job.OriginalFilename)
	cleanName = strings.TrimSuffix(cleanName, filepath.Ext(cleanName)) + ".pdf"
	s.serveVerifiedArtifact(w, r, job.ResultObjectKey, art.SizeBytes, art.SHA256Checksum, fmt.Sprintf(`inline; filename=%q`, cleanName))
}

// startConversionWorker starts the background document-processing worker goroutine
// that fairly alternates between conversion jobs and independent upload verifications.
func (s *appServer) startConversionWorker(ctx context.Context) {
	pollTicker := time.NewTicker(1 * time.Second)
	defer pollTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.convWake:
			s.processQueuedDocumentWork(ctx)
		case <-pollTicker.C:
			if s.cfg.independentUploadsEnabled {
				s.reconcileInterruptedDirectUploads(ctx)
			}
			s.processQueuedDocumentWork(ctx)
		}
	}
}

// processQueuedDocumentWork alternates fairly between conversion attempts and draft source
// verifications so neither workload starves the other.
func (s *appServer) processQueuedDocumentWork(ctx context.Context) {
	for ctx.Err() == nil {
		didConversion := s.processOneConversion(ctx)
		didVerification := s.processOneDraftVerification(ctx)
		didSubmission := s.processOneDraftSubmission(ctx)
		if !didConversion && !didVerification && !didSubmission {
			return
		}
	}
}

func (s *appServer) processQueuedConversions(ctx context.Context) {
	for s.processOneConversion(ctx) {
	}
}

func (s *appServer) processOneConversion(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	attHex, err := randomHex(16)
	if err != nil {
		return false
	}
	attemptID := "att_" + attHex

	job, err := s.db.ClaimNextConversionAttempt(ctx, attemptID, conversionLeaseDuration, time.Now().UTC())
	if err != nil {
		log.Printf("[CONVERSION] error claiming next conversion: %v", err)
		return false
	}
	if job == nil {
		return false
	}

	s.executeConversionJob(ctx, job)
	return true
}

// executeConversionJob bounds the complete attempt lifetime below its lease deadline,
// downloads the durable source, runs LibreOffice under the 60s conversion timeout,
// preserves source artifacts on transient storage/DB errors, and atomically publishes
// the fenced result artifact.
func (s *appServer) executeConversionJob(ctx context.Context, job *store.ConversionJob) {
	objStore, err := s.getObjectStore()
	if err != nil {
		log.Printf("[CONVERSION] object store unavailable for job %s: %v", job.ID, err)
		return
	}

	attemptCtx := ctx
	var attemptCancel context.CancelFunc
	if !job.LeaseExpiresAt.IsZero() {
		deadline := job.LeaseExpiresAt.Add(-15 * time.Second)
		if time.Until(deadline) <= 0 {
			log.Printf("[CONVERSION] lease nearly expired before starting job %s attempt %s", job.ID, job.AttemptID)
			return
		}
		attemptCtx, attemptCancel = context.WithDeadline(ctx, deadline)
		defer attemptCancel()
	}

	tmpRoot := s.cfg.jobsDir
	if strings.TrimSpace(tmpRoot) == "" {
		tmpRoot = os.TempDir()
	}
	_ = os.MkdirAll(tmpRoot, 0700)
	workDir, err := os.MkdirTemp(tmpRoot, "conv_exec_*")
	if err != nil {
		log.Printf("[CONVERSION] failed to create workDir for %s: %v", job.ID, err)
		return
	}
	defer os.RemoveAll(workDir)

	srcArt, err := s.db.GetArtifact(attemptCtx, job.SourceObjectKey)
	if err != nil {
		// Transient database read error: preserve source and leave lease to expire/retry.
		log.Printf("[CONVERSION] transient error reading source artifact %s: %v", job.SourceObjectKey, err)
		return
	}
	if srcArt == nil || srcArt.State != store.ArtifactStateAvailable {
		log.Printf("[CONVERSION] source artifact unavailable for job %s", job.ID)
		_ = s.db.FailConversionAttempt(attemptCtx, job.ID, job.AttemptID, "conversion source artifact unavailable", time.Now().UTC())
		return
	}

	srcPath, _, err := downloadObjectToTempFile(attemptCtx, objStore, workDir, job.SourceObjectKey, srcArt.SizeBytes, srcArt.SHA256Checksum)
	if err != nil {
		// Transient storage error: preserve source and do NOT mark failed.
		log.Printf("[CONVERSION] transient error downloading source %s for job %s: %v", job.SourceObjectKey, job.ID, err)
		return
	}

	outPath := filepath.Join(workDir, job.AttemptID+".pdf")

	convCtx, cancel := context.WithTimeout(attemptCtx, 60*time.Second)
	convErr := pdf.ConvertToPDF(convCtx, srcPath, job.OriginalFilename, outPath)
	convTimedOut := convCtx.Err() != nil
	cancel()

	if convErr != nil {
		log.Printf("[CONVERSION] Job %s attempt %s failed: %v", job.ID, job.AttemptID, convErr)
		errMsg := convErr.Error()
		if convTimedOut {
			errMsg = "document conversion timed out after 60 seconds"
		}
		if fErr := s.db.FailConversionAttempt(attemptCtx, job.ID, job.AttemptID, errMsg, time.Now().UTC()); fErr != nil && !errors.Is(fErr, store.ErrConversionFenced) {
			log.Printf("[CONVERSION] failed to persist failure for %s: %v", job.ID, fErr)
		}
		return
	}

	resSize, resSHA, err := computeFileSizeAndSHA256(outPath)
	if err != nil {
		errMsg := "converted PDF output invalid or exceeds 50 MB limit"
		if !errors.Is(err, objectstore.ErrTooLarge) {
			errMsg = fmt.Sprintf("converted PDF verification failed: %v", err)
		}
		_ = s.db.FailConversionAttempt(attemptCtx, job.ID, job.AttemptID, errMsg, time.Now().UTC())
		return
	}

	resultKey, err := objectstore.ConversionResultObjectKey(job.ID, job.AttemptID)
	if err != nil {
		log.Printf("[CONVERSION] invalid result key for %s: %v", job.ID, err)
		return
	}

	if err := s.db.StageArtifact(attemptCtx, store.DocumentArtifact{
		ObjectKey:      resultKey,
		Kind:           store.ArtifactKindConversionResult,
		OwnerID:        job.ID,
		SizeBytes:      resSize,
		SHA256Checksum: resSHA,
		OperationID:    job.AttemptID,
		LeaseExpiresAt: job.LeaseExpiresAt,
	}); err != nil {
		// Transient DB error: preserve source for retry.
		log.Printf("[CONVERSION] transient error staging result %s: %v", resultKey, err)
		return
	}

	if err := uploadVerifiedFileToStore(attemptCtx, objStore, resultKey, outPath, "application/pdf", resSize); err != nil {
		// Transient storage error: abort our staged result only, preserve source for retry.
		_, _ = s.db.AbortStagingToDeletePending(context.Background(), resultKey, job.AttemptID, time.Now().UTC())
		log.Printf("[CONVERSION] transient error uploading result %s: %v", resultKey, err)
		return
	}

	if err := s.db.CompleteConversionAttempt(attemptCtx, job.ID, job.AttemptID, resultKey, time.Now().UTC()); err != nil {
		if errors.Is(err, store.ErrConversionFenced) {
			_, _ = s.db.AbortStagingToDeletePending(context.Background(), resultKey, job.AttemptID, time.Now().UTC())
			log.Printf("[CONVERSION] stale attempt %s fenced for job %s", job.AttemptID, job.ID)
		} else {
			// Transient DB error: preserve source and staged result for reconciliation/retry.
			log.Printf("[CONVERSION] transient error completing job %s: %v", job.ID, err)
		}
		return
	}

	log.Printf("[CONVERSION] Job %s attempt %s completed successfully", job.ID, job.AttemptID)
}
