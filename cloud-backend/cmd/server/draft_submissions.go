package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/store"
)

type draftSubmissionRequest struct {
	KioskID   string                    `json:"kiosk_id"`
	Documents []draftSubmissionDocument `json:"documents"`
}

type draftSubmissionDocument struct {
	ID      string      `json:"document_id"`
	Options docItemMeta `json:"options"`
}

func (s *appServer) handleDraftSubmission(w http.ResponseWriter, r *http.Request, id string) {
	draft, ok := s.authenticateDraft(w, r)
	if !ok {
		return
	}
	var sub *store.DraftSubmission
	var err error
	switch {
	case id != "" && r.Method == http.MethodGet:
		sub, err = s.db.GetDraftSubmission(r.Context(), draft.ID, id)
	case id == "" && r.Method == http.MethodPost:
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		var payload draftSubmissionRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		decoder.DisallowUnknownFields()
		if key == "" || len(key) > 128 || decoder.Decode(&payload) != nil || decoder.Decode(new(any)) != io.EOF || !isValidRouteSegment(payload.KioskID) || len(payload.Documents) == 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid submission or idempotency key")
			return
		}
		ids := make([]string, 0, len(payload.Documents))
		seen := make(map[string]bool, len(payload.Documents))
		for _, doc := range payload.Documents {
			if !isValidRouteSegment(doc.ID) || seen[doc.ID] {
				writeJSONError(w, http.StatusBadRequest, "invalid or repeated document ID")
				return
			}
			seen[doc.ID] = true
			ids = append(ids, doc.ID)
		}
		encoded, marshalErr := json.Marshal(payload)
		suffix, idErr := randomHex(16)
		if marshalErr != nil || idErr != nil {
			writeJSONError(w, http.StatusInternalServerError, "could not encode submission")
			return
		}
		sub, err = s.db.SubmitDraft(r.Context(), store.DraftSubmission{ID: "sub_" + suffix, DraftID: draft.ID, Key: key, Payload: string(encoded), Documents: ids})
		if err == nil && sub.State == "PROCESSING" {
			s.wakeDraftWorker()
		}
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if err != nil {
		switch {
		case errors.Is(err, sql.ErrNoRows):
			http.NotFound(w, r)
		case errors.Is(err, store.ErrDraftExpired):
			writeJSONError(w, http.StatusGone, "draft expired")
		case errors.Is(err, store.ErrDraftSubmissionConflict):
			writeJSONError(w, http.StatusConflict, "submission conflicts with draft state, documents or idempotency key")
		default:
			writeJSONError(w, http.StatusServiceUnavailable, "submission unavailable")
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Location", "/api/drafts/submissions/"+sub.ID)
	if r.Method == http.MethodPost && sub.State == "PROCESSING" {
		w.WriteHeader(http.StatusAccepted)
	}
	response := map[string]any{"submission_id": sub.ID, "state": sub.State}
	if sub.Failure != "" {
		response["error"] = sub.Failure
	}
	if sub.Result != "" {
		var order store.Order
		if err = json.Unmarshal([]byte(sub.Result), &order); err != nil {
			return
		}
		response["order_id"] = order.OrderID
		response["display_code"] = order.Command.DisplayCode
		response["pin_expires_at"] = order.PINExpiresAt
		response["claim_token"] = order.ClaimToken
		response["recovery_token"] = order.ClaimToken
		response["total_price_paise"] = order.PricePaise
		response["total_pages"] = order.TotalPages
		response["total_sheets"] = order.TotalSheets
	}
	_ = json.NewEncoder(w).Encode(response)
}

func (s *appServer) processOneDraftSubmission(ctx context.Context) bool {
	if s.cfg == nil || !s.cfg.independentUploadsEnabled || ctx.Err() != nil {
		return false
	}
	lease, err := randomHex(16)
	if err != nil {
		return false
	}
	sub, err := s.db.ClaimDraftSubmission(ctx, lease, 10*time.Minute)
	if err != nil {
		log.Printf("[DRAFT_SUBMISSION] claim: %v", err)
		return false
	}
	if sub == nil {
		return false
	}
	workCtx, cancel := context.WithTimeout(ctx, 9*time.Minute)
	defer cancel()
	if reason := s.processDraftSubmission(workCtx, sub); reason != "" && ctx.Err() == nil {
		if err = s.db.FailDraftSubmission(ctx, sub, reason); err != nil {
			log.Printf("[DRAFT_SUBMISSION] record failure: %v", err)
		}
	} else if errors.Is(workCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		_ = s.db.FailDraftSubmission(ctx, sub, "document processing timed out")
	}
	return true
}

func (s *appServer) processDraftSubmission(ctx context.Context, sub *store.DraftSubmission) string {
	var payload draftSubmissionRequest
	if err := json.Unmarshal([]byte(sub.Payload), &payload); err != nil {
		return "invalid submission"
	}
	objects, err := s.getObjectStore()
	if err != nil {
		return ""
	}
	work, err := os.MkdirTemp("", "draft_sources_*")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(work)
	sources := make([]orderSource, 0, len(payload.Documents))
	options := make([]docItemMeta, 0, len(payload.Documents))
	for _, item := range payload.Documents {
		doc, err := s.db.GetDraftDocumentForOwner(ctx, sub.DraftID, item.ID)
		if errors.Is(err, store.ErrDraftDocumentNotFound) || (err == nil && doc.State != store.DraftDocStateVerifiedSource) {
			return "verified source is unavailable"
		}
		if err != nil {
			return ""
		}
		src, _, err := objects.Get(ctx, doc.ObjectKey)
		if errors.Is(err, objectstore.ErrNotFound) || errors.Is(err, objectstore.ErrTooLarge) {
			return "verified source is unavailable or oversized"
		}
		if err != nil {
			return ""
		}
		f, err := os.CreateTemp(work, "source_*")
		if err != nil {
			src.Close()
			return ""
		}
		n, copyErr := io.Copy(f, io.LimitReader(src, maxDocumentSizeBytes+1))
		closeErr := f.Close()
		src.Close()
		if copyErr != nil || closeErr != nil {
			return ""
		}
		if n != doc.ActualSizeBytes || n <= 0 || n > maxDocumentSizeBytes {
			return "verified source failed integrity check"
		}
		size, digest, err := computeFileSizeAndSHA256(f.Name())
		if errors.Is(err, objectstore.ErrTooLarge) || (err == nil && (size != doc.ActualSizeBytes || !strings.EqualFold(digest, doc.ActualSHA256))) {
			return "verified source failed integrity check"
		}
		if err != nil {
			return ""
		}
		path := f.Name()
		sources = append(sources, orderSource{filename: doc.OriginalFilename, open: func() (io.ReadCloser, error) { return os.Open(path) }})
		options = append(options, item.Options)
	}
	_, failure := s.processOrder(ctx, nil, payload.KioskID, sources, options, sub)
	if failure != nil && ((failure.status >= 400 && failure.status < 500) || failure.code != "") {
		return "document options, content or kiosk availability prevented order acceptance"
	}
	return ""
}
