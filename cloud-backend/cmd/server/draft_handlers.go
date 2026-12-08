package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
)

const (
	draftOwnerCookieName           = "xeroxgo_draft_token"
	draftVerificationLeaseDuration = 2 * time.Minute
)

func generateDraftOwnerToken() (rawToken string, tokenHash string, err error) {
	b := make([]byte, 32) // 256-bit random token
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	rawToken = hex.EncodeToString(b)
	return rawToken, hashDraftOwnerToken(rawToken), nil
}

func hashDraftOwnerToken(rawToken string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(rawToken)))
	return hex.EncodeToString(sum[:])
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func (s *appServer) setDraftOwnerCookie(w http.ResponseWriter, r *http.Request, rawToken string, expiresAt time.Time) {
	maxAge := int(time.Until(expiresAt).Seconds())
	if maxAge < 0 {
		maxAge = 0
	}
	http.SetCookie(w, &http.Cookie{
		Name:     draftOwnerCookieName,
		Value:    rawToken,
		Path:     "/api/drafts",
		Expires:  expiresAt,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   s.isSecureCookieRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *appServer) clearDraftOwnerCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     draftOwnerCookieName,
		Value:    "",
		Path:     "/api/drafts",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.isSecureCookieRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *appServer) authenticateDraft(w http.ResponseWriter, r *http.Request) (*store.CustomerDraft, bool) {
	setNoCacheHeaders(w)
	cookie, err := r.Cookie(draftOwnerCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		writeJSONError(w, http.StatusUnauthorized, "missing draft session")
		return nil, false
	}
	draft, err := s.db.GetCustomerDraftByTokenHash(r.Context(), hashDraftOwnerToken(cookie.Value), s.nowUTC())
	if err != nil {
		switch {
		case errors.Is(err, store.ErrDraftExpired):
			writeJSONError(w, http.StatusGone, "draft expired")
		case errors.Is(err, store.ErrDraftRevoked):
			writeJSONError(w, http.StatusUnauthorized, "draft revoked")
		case errors.Is(err, store.ErrDraftNotFound):
			writeJSONError(w, http.StatusUnauthorized, "invalid draft session")
		default:
			writeJSONError(w, http.StatusServiceUnavailable, "draft lookup unavailable")
		}
		return nil, false
	}
	if isStateChangingMethod(r.Method) && !s.requireSameOrigin(w, r) {
		return nil, false
	}
	return draft, true
}

func (s *appServer) wakeDraftWorker() {
	if s == nil || s.convWake == nil {
		return
	}
	select {
	case s.convWake <- struct{}{}:
	default:
	}
}

func (s *appServer) handleDraftRoot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	setNoCacheHeaders(w)
	if !s.requireSameOrigin(w, r) {
		return
	}
	rawToken, tokenHash, err := generateDraftOwnerToken()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to generate draft token")
		return
	}
	idHex, err := randomHex(12)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to generate draft id")
		return
	}
	now := s.nowUTC()
	expiresAt := now.Add(store.DraftLifetime)
	draft, err := s.db.CreateCustomerDraft(r.Context(), "dft_"+idHex, tokenHash, now, expiresAt)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to create draft")
		return
	}
	s.setDraftOwnerCookie(w, r, rawToken, draft.ExpiresAt)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"draft_id":   draft.ID,
		"state":      draft.State,
		"expires_at": draft.ExpiresAt.Format(time.RFC3339),
	})
}

func (s *appServer) handleDraftRoutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/drafts/")
	switch {
	case rest == "submissions":
		s.handleDraftSubmission(w, r, "")
	case strings.HasPrefix(rest, "submissions/") && isValidRouteSegment(strings.TrimPrefix(rest, "submissions/")):
		s.handleDraftSubmission(w, r, strings.TrimPrefix(rest, "submissions/"))
	case rest == "current":
		s.handleDraftCurrent(w, r)
	case rest == "documents":
		s.handleDraftDocumentsCollection(w, r)
	case strings.HasPrefix(rest, "documents/"):
		sub := strings.TrimPrefix(rest, "documents/")
		parts := strings.Split(sub, "/")
		if len(parts) == 1 && isValidRouteSegment(parts[0]) {
			s.handleDraftDocumentItem(w, r, parts[0])
			return
		}
		if len(parts) == 2 && isValidRouteSegment(parts[0]) && parts[1] == "complete" {
			s.handleDraftDocumentComplete(w, r, parts[0])
			return
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *appServer) handleDraftCurrent(w http.ResponseWriter, r *http.Request) {
	draft, ok := s.authenticateDraft(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		docs, err := s.db.ListDraftDocuments(r.Context(), draft.ID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to list draft documents")
			return
		}
		docOut := make([]map[string]any, 0, len(docs))
		for _, d := range docs {
			docOut = append(docOut, formatDraftDocumentJSON(&d))
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"draft_id":   draft.ID,
			"state":      draft.State,
			"expires_at": draft.ExpiresAt.Format(time.RFC3339),
			"documents":  docOut,
		})
	case http.MethodDelete:
		if err := s.db.RevokeCustomerDraft(r.Context(), draft.ID, time.Time{}); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to revoke draft")
			return
		}
		s.clearDraftOwnerCookie(w, r)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "revoked"})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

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
		Filename          string `json:"filename"`
		ContentType       string `json:"content_type"`
		ExpectedSizeBytes int64  `json:"expected_size_bytes"`
		ExpectedSHA256    string `json:"expected_sha256"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	filename := filepath.Base(strings.TrimSpace(req.Filename))
	if filename == "" || filename == "." || filename == ".." {
		writeJSONError(w, http.StatusBadRequest, "filename is required")
		return
	}
	if req.ExpectedSizeBytes <= 0 {
		writeJSONError(w, http.StatusBadRequest, "expected_size_bytes must be positive")
		return
	}
	if req.ExpectedSizeBytes > objectstore.MaxObjectSizeBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("expected_size_bytes exceeds %d byte limit", objectstore.MaxObjectSizeBytes))
		return
	}
	shaHex := strings.ToLower(strings.TrimSpace(req.ExpectedSHA256))
	if !isValidSHA256Hex(shaHex) {
		writeJSONError(w, http.StatusBadRequest, "expected_sha256 must be a 64-character hex digest")
		return
	}
	contentType := strings.TrimSpace(req.ContentType)
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	objStore, err := s.getObjectStore()
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "document storage unavailable")
		return
	}
	signer, ok := objStore.(objectstore.SignedUploadSigner)
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "signed direct upload not supported by active storage backend")
		return
	}

	docHex, err := randomHex(12)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to generate document id")
		return
	}
	attHex, err := randomHex(12)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to generate attempt id")
		return
	}
	docID := "doc_" + docHex
	attID := "att_" + attHex
	objectKey, err := objectstore.DraftSourceObjectKey(draft.ID, docID, attID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to construct object key")
		return
	}

	now := s.nowUTC()
	cleanupHorizon := now.Add(store.DraftConservativeCleanupHorizon)

	// Persist authorization record with conservative cleanup horizon BEFORE issuing signed token.
	if err := s.db.CreateDraftDocumentAndAttempt(r.Context(), store.DraftDocument{
		ID:                docID,
		DraftID:           draft.ID,
		OriginalFilename:  filename,
		ContentType:       contentType,
		ExpectedSizeBytes: req.ExpectedSizeBytes,
		ExpectedSHA256:    shaHex,
		CurrentAttemptID:  attID,
		ObjectKey:         objectKey,
		CleanupHorizonAt:  cleanupHorizon,
	}, time.Time{}); err != nil {
		switch {
		case errors.Is(err, store.ErrDraftExpired):
			writeJSONError(w, http.StatusGone, "draft expired")
		case errors.Is(err, store.ErrDraftRevoked):
			writeJSONError(w, http.StatusUnauthorized, "draft revoked")
		default:
			writeJSONError(w, http.StatusInternalServerError, "failed to record document authorization")
		}
		return
	}

	signCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	grant, err := signer.CreateSignedUploadToken(signCtx, objectKey)
	if err != nil {
		// Revoke persisted authorization if token issuance fails; key is never reused.
		_ = s.db.RevokeDraftDocument(context.Background(), draft.ID, docID, time.Time{})
		writeJSONError(w, http.StatusBadGateway, "failed to issue signed upload token")
		return
	}

	if grant.TokenExpiresAt.IsZero() {
		_ = s.db.RevokeDraftDocument(context.Background(), draft.ID, docID, time.Time{})
		writeJSONError(w, http.StatusBadGateway, "signed upload token missing expiry")
		return
	}

	finalHorizon, recErr := s.db.RecordIssuedDraftTokenExpiry(
		r.Context(),
		draft.ID,
		docID,
		attID,
		grant.TokenExpiresAt,
		grant.TokenExpiresAt.Add(15*time.Minute),
		time.Time{},
	)
	if recErr != nil {
		switch {
		case errors.Is(recErr, store.ErrDraftExpired):
			writeJSONError(w, http.StatusGone, "draft expired")
		case errors.Is(recErr, store.ErrDraftRevoked):
			writeJSONError(w, http.StatusUnauthorized, "draft revoked")
		case errors.Is(recErr, store.ErrDraftDocumentConflict):
			writeJSONError(w, http.StatusConflict, "document authorization revoked or superseded")
		default:
			writeJSONError(w, http.StatusInternalServerError, "failed to persist token expiry")
		}
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"draft_id":            draft.ID,
		"document_id":         docID,
		"attempt_id":          attID,
		"object_key":          objectKey,
		"expected_size_bytes": req.ExpectedSizeBytes,
		"expected_sha256":     shaHex,
		"state":               store.DraftDocStateUploading,
		"token_expires_at":    grant.TokenExpiresAt.Format(time.RFC3339),
		"cleanup_horizon_at":  finalHorizon.Format(time.RFC3339),
		"upload": map[string]string{
			"bucket":   grant.Bucket,
			"endpoint": grant.Endpoint,
			"token":    grant.Token,
		},
	})
}

func (s *appServer) handleDraftDocumentItem(w http.ResponseWriter, r *http.Request, docID string) {
	draft, ok := s.authenticateDraft(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		doc, err := s.db.GetDraftDocumentForOwner(r.Context(), draft.ID, docID)
		if err != nil {
			if errors.Is(err, store.ErrDraftDocumentNotFound) {
				writeJSONError(w, http.StatusNotFound, "document not found")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "failed to load document")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(formatDraftDocumentJSON(doc))
	case http.MethodDelete:
		if err := s.db.RevokeDraftDocument(r.Context(), draft.ID, docID, time.Time{}); err != nil {
			if errors.Is(err, store.ErrDraftDocumentNotFound) {
				writeJSONError(w, http.StatusNotFound, "document not found")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "failed to revoke document")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "revoked", "document_id": docID})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *appServer) handleDraftDocumentComplete(w http.ResponseWriter, r *http.Request, docID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	draft, ok := s.authenticateDraft(w, r)
	if !ok {
		return
	}

	var req struct {
		AttemptID string `json:"attempt_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8*1024)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	attemptID := strings.TrimSpace(req.AttemptID)
	if attemptID == "" {
		writeJSONError(w, http.StatusBadRequest, "attempt_id is required")
		return
	}

	doc, err := s.db.EnqueueDraftDocumentVerification(r.Context(), draft.ID, docID, attemptID, time.Time{})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrDraftDocumentNotFound):
			writeJSONError(w, http.StatusNotFound, "document not found")
		case errors.Is(err, store.ErrDraftExpired):
			writeJSONError(w, http.StatusGone, "draft expired")
		case errors.Is(err, store.ErrDraftRevoked):
			writeJSONError(w, http.StatusUnauthorized, "draft revoked")
		case errors.Is(err, store.ErrDraftDocumentConflict):
			writeJSONError(w, http.StatusConflict, "document attempt conflict or revoked")
		default:
			writeJSONError(w, http.StatusInternalServerError, "failed to enqueue verification")
		}
		return
	}

	if doc.State == store.DraftDocStateVerifying {
		s.wakeDraftWorker()
	}

	status := http.StatusAccepted
	if doc.State == store.DraftDocStateVerifiedSource {
		status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(formatDraftDocumentJSON(doc))
}

func formatDraftDocumentJSON(d *store.DraftDocument) map[string]any {
	tokenExp := ""
	if !d.TokenExpiresAt.IsZero() {
		tokenExp = d.TokenExpiresAt.Format(time.RFC3339)
	}
	return map[string]any{
		"document_id":        d.ID,
		"draft_id":           d.DraftID,
		"original_filename":  d.OriginalFilename,
		"content_type":       d.ContentType,
		"expected_size_bytes": d.ExpectedSizeBytes,
		"expected_sha256":    d.ExpectedSHA256,
		"attempt_id":         d.CurrentAttemptID,
		"object_key":         d.ObjectKey,
		"state":              d.State,
		"token_expires_at":   tokenExp,
		"cleanup_horizon_at": d.CleanupHorizonAt.Format(time.RFC3339),
		"actual_size_bytes":  d.ActualSizeBytes,
		"actual_sha256":      d.ActualSHA256,
		"failure_reason":     d.FailureReason,
	}
}

func (s *appServer) processOneDraftVerification(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	leaseHex, err := randomHex(8)
	if err != nil {
		return false
	}
	leaseID := "dvl_" + leaseHex
	doc, err := s.db.ClaimNextDraftVerification(ctx, leaseID, draftVerificationLeaseDuration, time.Time{})
	if err != nil {
		log.Printf("[DRAFT_VERIFY] claim error: %v", err)
		return false
	}
	if doc == nil {
		return false
	}
	s.verifyDraftDocument(ctx, doc, leaseID)
	return true
}

func (s *appServer) processNextDraftVerification(ctx context.Context) {
	for s.processOneDraftVerification(ctx) {
	}
}

func (s *appServer) verifyDraftDocument(ctx context.Context, doc *store.DraftDocument, leaseID string) {
	objStore, err := s.getObjectStore()
	if err != nil {
		log.Printf("[DRAFT_VERIFY] object store unavailable for %s: %v", doc.ID, err)
		return
	}

	verifyCtx := ctx
	var cancel context.CancelFunc
	if !doc.LeaseExpiresAt.IsZero() {
		deadline := doc.LeaseExpiresAt.Add(-10 * time.Second)
		if time.Until(deadline) <= 0 {
			return
		}
		verifyCtx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}

	rc, _, err := objStore.Get(verifyCtx, doc.ObjectKey)
	if err != nil {
		if errors.Is(err, objectstore.ErrNotFound) {
			_ = s.db.FailDraftVerification(verifyCtx, doc.DraftID, doc.ID, doc.CurrentAttemptID, leaseID, "uploaded source object not found", time.Time{})
			return
		}
		if errors.Is(err, objectstore.ErrTooLarge) {
			_ = s.db.FailDraftVerification(verifyCtx, doc.DraftID, doc.ID, doc.CurrentAttemptID, leaseID, "uploaded source exceeds 50 MB limit", time.Time{})
			return
		}
		// Transient storage error: leave lease to expire for recovery.
		log.Printf("[DRAFT_VERIFY] transient get error for %s: %v", doc.ID, err)
		return
	}

	h := sha256.New()
	actualSize, copyErr := io.Copy(h, io.LimitReader(rc, objectstore.MaxObjectSizeBytes+1))
	_ = rc.Close()
	if copyErr != nil {
		log.Printf("[DRAFT_VERIFY] transient stream error for %s: %v", doc.ID, copyErr)
		return
	}
	if actualSize > objectstore.MaxObjectSizeBytes {
		_ = s.db.FailDraftVerification(verifyCtx, doc.DraftID, doc.ID, doc.CurrentAttemptID, leaseID, "uploaded source exceeds 50 MB limit", time.Time{})
		return
	}
	if actualSize != doc.ExpectedSizeBytes {
		_ = s.db.FailDraftVerification(verifyCtx, doc.DraftID, doc.ID, doc.CurrentAttemptID, leaseID,
			fmt.Sprintf("size mismatch: got %d bytes, expected %d", actualSize, doc.ExpectedSizeBytes), time.Time{})
		return
	}
	actualSHA := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(actualSHA, doc.ExpectedSHA256) {
		_ = s.db.FailDraftVerification(verifyCtx, doc.DraftID, doc.ID, doc.CurrentAttemptID, leaseID, "sha256 checksum mismatch", time.Time{})
		return
	}

	if err := s.db.PublishVerifiedDraftSource(verifyCtx, doc.DraftID, doc.ID, doc.CurrentAttemptID, leaseID, actualSize, actualSHA, time.Time{}); err != nil {
		if !errors.Is(err, store.ErrDraftVerificationFenced) {
			log.Printf("[DRAFT_VERIFY] transient publish error for %s: %v", doc.ID, err)
		}
	}
}
