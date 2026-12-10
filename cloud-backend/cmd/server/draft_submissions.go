package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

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
		case errors.Is(err, store.ErrDraftSubmissionTooLarge):
			writeJSONError(w, http.StatusRequestEntityTooLarge, "combined order documents exceed 50 MB")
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
	if sub.FailureCode != "" {
		response["code"] = sub.FailureCode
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
	if code, reason := s.processDraftSubmission(workCtx, sub); reason != "" && ctx.Err() == nil {
		if err = s.db.FailDraftSubmission(ctx, sub, code, reason); err != nil {
			log.Printf("[DRAFT_SUBMISSION] record failure: %v", err)
		}
	} else if errors.Is(workCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		_ = s.db.FailDraftSubmission(ctx, sub, "PROCESSING_TIMEOUT", "Document processing timed out. Please try again.")
	}
	return true
}

func safeSubmissionFailure(failure *orderProcessingError) (string, string) {
	if failure == nil {
		return "", ""
	}
	code := strings.TrimSpace(failure.code)
	switch code {
	case "INSUFFICIENT_PAPER":
		return code, "Not enough paper is available at this kiosk for this order. Reduce pages or copies, or try another kiosk."
	case "PAPER_LOW":
		return code, "Printer paper is too low for this order. Reduce pages or copies, or try another kiosk."
	case "PRINTER_OFFLINE":
		return code, "Kiosk printer is offline. Wait for it to reconnect or try another kiosk."
	case "TELEMETRY_MISSING", "TELEMETRY_STALE":
		return code, "Printer readiness telemetry is stale or unavailable. Please wait a moment and try again."
	case "TELEMETRY_UNVERIFIED":
		return code, "Printer readiness could not be verified. Please wait a moment and try again."
	case "MALFORMED_TELEMETRY":
		return code, "Kiosk reported invalid printer telemetry. Please try again or use another kiosk."
	case "PAPER_UNKNOWN":
		return code, "Printer paper inventory cannot be verified and may require attendant calibration. Please try another kiosk or wait for attendant calibration."
	case "EXECUTION_UNSAFE":
		return code, "Kiosk safety barrier is active and cannot accept orders right now."
	case "PRINTER_NOT_ACCEPTING":
		return code, "Kiosk printer is currently not accepting print jobs. Please try again shortly."
	case "PRINTER_ERROR":
		return code, "Kiosk printer reported a fault and cannot accept orders right now."
	case "MAINTENANCE_ACTIVE":
		return code, "Kiosk is currently in maintenance mode. Please try again later."
	case "PROCESSING_TIMEOUT":
		return code, "Document processing timed out. Please try again."
	case "INVALID_DOCUMENT_SETTINGS":
		return code, "Invalid document print settings or page range. Check your options and try again."
	case "SOURCE_UNAVAILABLE":
		return code, "One of your uploaded documents is no longer available. Remove or re-upload it and try again."
	case "SOURCE_INTEGRITY":
		return code, "One of your uploaded documents failed integrity check. Remove or re-upload it and try again."
	case "DOCUMENT_TOO_LARGE":
		return code, "One of your documents exceeds the 50 MB size limit."
	case "DOCUMENT_PROCESSING_FAILED":
		return code, "One of your documents could not be prepared for printing. Remove or re-upload it and try again."
	case "DRAFT_EXPIRED":
		return code, "Your upload session expired. Please upload your documents again."
	case "SUBMISSION_CONFLICT":
		return code, "Submission is no longer eligible because your draft or document state changed."
	case "TEMPORARY_UNAVAILABLE":
		return code, "Temporary server or storage issue while preparing your order. Please try again."
	}
	if failure.status >= 500 || failure.status == http.StatusBadGateway || failure.status == http.StatusServiceUnavailable {
		if code == "" {
			code = "TEMPORARY_UNAVAILABLE"
		}
		return code, "Temporary server or storage issue while preparing your order. Please try again."
	}
	if code == "" {
		code = "DOCUMENT_PROCESSING_FAILED"
	}
	return code, "Document options, content, or kiosk availability prevented order acceptance."
}

func (s *appServer) processDraftSubmission(ctx context.Context, sub *store.DraftSubmission) (string, string) {
	started := time.Now()
	var payload draftSubmissionRequest
	if err := json.Unmarshal([]byte(sub.Payload), &payload); err != nil {
		log.Printf("[DRAFT_SUBMISSION] submission_id=%s stage=decode_payload doc_index=-1 code=INVALID_DOCUMENT_SETTINGS elapsed_ms=%d", sub.ID, time.Since(started).Milliseconds())
		return "INVALID_DOCUMENT_SETTINGS", "Invalid submission payload."
	}
	sources := make([]orderSource, 0, len(payload.Documents))
	options := make([]docItemMeta, 0, len(payload.Documents))
	for _, item := range payload.Documents {
		sources = append(sources, orderSource{draftDocumentID: item.ID})
		options = append(options, item.Options)
	}
	_, failure := s.processOrder(ctx, nil, payload.KioskID, sources, options, sub)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		log.Printf("[DRAFT_SUBMISSION] submission_id=%s stage=timeout doc_index=-1 code=PROCESSING_TIMEOUT elapsed_ms=%d", sub.ID, time.Since(started).Milliseconds())
		return "PROCESSING_TIMEOUT", "Document processing timed out. Please try again."
	}
	if failure != nil {
		code, msg := safeSubmissionFailure(failure)
		stage := failure.stage
		if stage == "" {
			stage = "process_order"
		}
		log.Printf("[DRAFT_SUBMISSION] submission_id=%s stage=%s doc_index=%d code=%s elapsed_ms=%d", sub.ID, stage, failure.docIndex, code, time.Since(started).Milliseconds())
		return code, msg
	}
	log.Printf("[DRAFT_SUBMISSION] submission_id=%s stage=accepted doc_index=-1 code=OK elapsed_ms=%d", sub.ID, time.Since(started).Milliseconds())
	return "", ""
}
