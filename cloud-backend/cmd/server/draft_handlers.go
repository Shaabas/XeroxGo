package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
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
			docOut = append(docOut, formatDraftDocumentJSON(&d, s.nowUTC()))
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
		response := formatDraftDocumentJSON(doc, s.nowUTC())
		if doc.State == store.DraftDocStateVerifiedSource {
			source, sourceErr := s.db.GetDraftSourcePDF(r.Context(), draft.ID, doc.ID)
			if sourceErr != nil {
				writeJSONError(w, http.StatusServiceUnavailable, "document PDF metadata unavailable")
				return
			}
			objects, err := s.getObjectStore()
			signer, ok := objects.(objectstore.PDFViewerSigner)
			if err != nil || !ok {
				writeJSONError(w, http.StatusServiceUnavailable, "PDF viewing unavailable")
				return
			}
			signAt := s.nowUTC()
			ttl := min(15*time.Minute, draft.ExpiresAt.Sub(signAt)-5*time.Second)
			if ttl < time.Second {
				writeJSONError(w, http.StatusGone, "draft expired")
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()
			viewURL, err := signer.SignPDFView(ctx, source.Key, ttl)
			if err != nil {
				writeJSONError(w, http.StatusServiceUnavailable, "PDF viewing unavailable")
				return
			}
			response["page_count"] = source.Pages
			response["source_size_bytes"] = source.Size
			response["source_pdf_url"] = viewURL
			response["source_pdf_expires_at"] = signAt.Add(ttl.Truncate(time.Second)).Format(time.RFC3339Nano)
		}
		_ = json.NewEncoder(w).Encode(response)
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

func formatDraftDocumentJSON(d *store.DraftDocument, now time.Time) map[string]any {
	return map[string]any{
		"document_id":         d.ID,
		"draft_id":            d.DraftID,
		"original_filename":   d.OriginalFilename,
		"expected_size_bytes": d.ExpectedSizeBytes,
		"state":               d.State,
		"upload_active":       d.State == store.DraftDocStateUploading && d.LeaseExpiresAt.After(now),
		"actual_size_bytes":   d.ActualSizeBytes,
		"failure_reason":      d.FailureReason,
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

	s.prepareDraftSourcePDF(verifyCtx, doc, leaseID, objStore)
}
