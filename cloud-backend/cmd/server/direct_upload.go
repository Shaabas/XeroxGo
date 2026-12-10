package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/pdf"
	"xeroxgo/cloud-backend/internal/store"
)

const directUploadPath = "/api/document-upload"
const directUploadGrantTTL = 5 * time.Minute

var directDocumentID = regexp.MustCompile(`^doc_[0-9a-f]{32}$`)

func (s *appServer) handleDraftDocumentsCollection(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	draft, ok := s.authenticateDraft(w, r)
	if !ok {
		return
	}
	var req struct {
		ID       string `json:"document_id"`
		Filename string `json:"filename"`
		Size     int64  `json:"expected_size_bytes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSONError(w, 400, "invalid document authorization request")
		return
	}
	filename := filepath.Base(strings.TrimSpace(req.Filename))
	if !directDocumentID.MatchString(req.ID) || !pdf.IsSupportedFormat(filename) || len(filename) > 255 || req.Size <= 0 {
		writeJSONError(w, 400, "invalid document ID, format, or size")
		return
	}
	if req.Size > maxDocumentSizeBytes {
		writeJSONError(w, 413, "document exceeds 50 MB")
		return
	}
	if _, err := s.getObjectStore(); err != nil {
		writeJSONError(w, 503, "document storage unavailable")
		return
	}

	old, err := s.db.GetDraftDocumentForOwner(r.Context(), draft.ID, req.ID)
	if err != nil && !errors.Is(err, store.ErrDraftDocumentNotFound) {
		writeJSONError(w, 503, "document unavailable")
		return
	}
	now := s.nowUTC()
	if old != nil {
		if old.OriginalFilename != filename || old.ExpectedSizeBytes != req.Size ||
			!strings.HasPrefix(old.CurrentAttemptID, "att_direct_") || old.State != store.DraftDocStateUploading ||
			old.LeaseExpiresAt.After(now) {
			writeJSONError(w, 409, "document already has an upload or is being processed")
			return
		}
		if old.ExpectedSHA256 != "" {
			recovered, err := s.recoverDirectUpload(r.Context(), old)
			if err != nil {
				writeJSONError(w, 503, "upload outcome unavailable")
				return
			}
			if recovered {
				writeJSONError(w, 409, "upload already accepted")
				return
			}
		}
	}
	raw, hash, err := generateDraftOwnerToken()
	if err != nil {
		writeJSONError(w, 503, "upload authorization unavailable")
		return
	}
	attempt := "att_direct_" + hash
	key, err := objectstore.DraftSourceObjectKey(draft.ID, req.ID, attempt)
	if err != nil {
		writeJSONError(w, 400, "invalid document ID")
		return
	}
	contentType := "application/octet-stream"
	if strings.EqualFold(filepath.Ext(filename), ".pdf") {
		contentType = "application/pdf"
	}
	doc := &store.DraftDocument{
		ID: req.ID, DraftID: draft.ID, OriginalFilename: filename, ContentType: contentType,
		ExpectedSizeBytes: req.Size, CurrentAttemptID: attempt, ObjectKey: key,
		TokenExpiresAt: now.Add(directUploadGrantTTL), CleanupHorizonAt: now.Add(store.DraftConservativeCleanupHorizon),
	}
	if doc.TokenExpiresAt.After(draft.ExpiresAt) {
		doc.TokenExpiresAt = draft.ExpiresAt
	}
	if old == nil {
		err = s.db.CreateDraftDocumentAndAttempt(r.Context(), *doc, time.Time{})
	} else {
		err = s.db.RotateDirectUpload(r.Context(), old, doc)
	}
	if err != nil {
		if errors.Is(err, store.ErrDraftExpired) || errors.Is(err, store.ErrDraftRevoked) {
			writeJSONError(w, 410, "draft expired")
			return
		}
		if errors.Is(err, store.ErrDraftDocumentConflict) {
			writeJSONError(w, 409, "upload already active")
			return
		}
		writeJSONError(w, 503, "could not authorize upload")
		return
	}
	setNoCacheHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"document_id": doc.ID, "upload_token": raw})
}

func (s *appServer) handleDirectDocumentUpload(w http.ResponseWriter, r *http.Request) {
	setNoCacheHeaders(w)
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !isValidSHA256Hex(raw) {
		writeJSONError(w, 401, "invalid upload grant")
		return
	}
	if r.ContentLength > maxDocumentSizeBytes {
		writeJSONError(w, 413, "document exceeds 50 MB")
		return
	}
	if s.directUploads.Add(1) > 2 {
		s.directUploads.Add(-1)
		w.Header().Set("Retry-After", "2")
		writeJSONError(w, http.StatusTooManyRequests, "upload capacity busy")
		return
	}
	defer s.directUploads.Add(-1)
	objects, err := s.getObjectStore()
	if err != nil {
		writeJSONError(w, 503, "document storage unavailable")
		return
	}
	doc, err := s.db.ClaimDirectUpload(r.Context(), "att_direct_"+hashDraftOwnerToken(raw))
	if err != nil {
		if errors.Is(err, store.ErrDraftDocumentConflict) {
			writeJSONError(w, 409, "upload grant expired or consumed")
			return
		}
		if errors.Is(err, store.ErrDraftDocumentNotFound) || errors.Is(err, store.ErrDraftExpired) {
			writeJSONError(w, 401, "invalid upload grant")
			return
		}
		writeJSONError(w, 503, "upload authorization unavailable")
		return
	}
	staged := false
	defer func() {
		if !staged {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer cancel()
			s.db.ReleaseInterruptedDirectUpload(cleanup, doc)
		}
	}()
	if r.ContentLength != doc.ExpectedSizeBytes {
		writeJSONError(w, 400, "upload size differs from authorization")
		return
	}
	deadline := doc.LeaseExpiresAt.Add(-time.Minute)
	if err := http.NewResponseController(w).SetReadDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		writeJSONError(w, 503, "upload unavailable")
		return
	}
	f, err := os.CreateTemp("", "xeroxgo-original-*")
	if err != nil {
		writeJSONError(w, 503, "upload workspace unavailable")
		return
	}
	defer os.Remove(f.Name())
	hash := sha256.New()
	r.Body = http.MaxBytesReader(w, r.Body, doc.ExpectedSizeBytes)
	n, err := io.Copy(io.MultiWriter(f, hash), r.Body)
	closeErr := f.Close()
	if err != nil || closeErr != nil || n != doc.ExpectedSizeBytes {
		writeJSONError(w, 400, "incomplete upload")
		return
	}
	ctx, cancel := context.WithDeadline(r.Context(), doc.LeaseExpiresAt)
	defer cancel()
	if err := s.db.StageDirectUpload(ctx, doc, hex.EncodeToString(hash.Sum(nil))); err != nil {
		writeJSONError(w, 409, "upload no longer active")
		return
	}
	staged = true
	if err := uploadVerifiedFileToStore(ctx, objects, doc.ObjectKey, f.Name(), doc.ContentType, n); err != nil {
		writeJSONError(w, 503, "upload outcome unavailable")
		return
	}
	publish, publishCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer publishCancel()
	if _, err := s.db.PublishDirectUpload(publish, doc.DraftID, doc.ID, doc.CurrentAttemptID); err != nil {
		writeJSONError(w, 409, "upload no longer active")
		return
	}
	s.wakeDraftWorker()
	w.WriteHeader(http.StatusAccepted)
}

// recoverDirectUpload reconciles only the immutable key recorded before the write.
func (s *appServer) recoverDirectUpload(ctx context.Context, doc *store.DraftDocument) (bool, error) {
	obj, err := s.getObjectStore()
	if err != nil {
		return false, err
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	info, err := obj.Head(probe, doc.ObjectKey)
	if errors.Is(err, objectstore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.SizeBytes != doc.ExpectedSizeBytes {
		return false, nil
	}
	_, err = s.db.EnqueueDraftDocumentVerification(ctx, doc.DraftID, doc.ID, doc.CurrentAttemptID, time.Time{})
	return err == nil, err
}

func (s *appServer) reconcileInterruptedDirectUploads(ctx context.Context) {
	docs, err := s.db.ListInterruptedDirectUploads(ctx, 4)
	if err != nil {
		return
	}
	for i := range docs {
		recovered, err := s.recoverDirectUpload(ctx, &docs[i])
		if !recovered || err != nil {
			now := s.nowUTC()
			_ = s.db.ScheduleDraftAttemptCleanupRetry(ctx, docs[i].CurrentAttemptID, now.Add(time.Minute), now)
		}
	}
}
