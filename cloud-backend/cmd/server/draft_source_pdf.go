package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/pdf"
	"xeroxgo/cloud-backend/internal/store"
)

func (s *appServer) prepareDraftSourcePDF(ctx context.Context, doc *store.DraftDocument, lease string, objects objectstore.Store) {
	fail := func(reason string) {
		if err := s.db.FailDraftVerification(ctx, doc.DraftID, doc.ID, doc.CurrentAttemptID, lease, reason, time.Time{}); err != nil && !errors.Is(err, store.ErrDraftVerificationFenced) {
			log.Printf("[DRAFT_VERIFY] fail: %v", err)
		}
	}
	work, err := os.MkdirTemp(s.cfg.jobsDir, "draft_pdf_*")
	if err != nil {
		log.Printf("[DRAFT_VERIFY] workspace: %v", err)
		return
	}
	defer os.RemoveAll(work)
	path, _, err := downloadObjectToTempFile(ctx, objects, work, doc.ObjectKey, doc.ExpectedSizeBytes, doc.ExpectedSHA256)
	switch {
	case errors.Is(err, objectstore.ErrNotFound), errors.Is(err, objectstore.ErrTooLarge), errors.Is(err, errArtifactIntegrity):
		fail("uploaded source failed integrity verification")
		return
	case err != nil:
		log.Printf("[DRAFT_VERIFY] download: %v", err)
		return
	}
	source := store.DraftSourcePDF{Key: doc.ObjectKey, Size: doc.ExpectedSizeBytes, SHA: doc.ExpectedSHA256}
	if strings.EqualFold(filepath.Ext(doc.OriginalFilename), ".pdf") {
		pdfPath := filepath.Join(work, "source.pdf")
		if err = os.Rename(path, pdfPath); err != nil {
			return
		}
		path = pdfPath
	} else {
		input := filepath.Join(work, "source"+strings.ToLower(filepath.Ext(doc.OriginalFilename)))
		if err = os.Rename(path, input); err != nil {
			return
		}
		path = filepath.Join(work, "prepared.pdf")
		if err = pdf.ConvertToPDF(ctx, input, doc.OriginalFilename, path); err != nil {
			fail("document conversion failed")
			return
		}
		source.Size, source.SHA, err = computeFileSizeAndSHA256(path)
		if err != nil {
			fail("converted PDF is empty or exceeds the document limit")
			return
		}
		source.Key, err = objectstore.ConversionResultObjectKey("conv_"+doc.ID, "att_"+lease)
		if err != nil {
			return
		}
	}
	cmd := exec.CommandContext(ctx, "qpdf", "--warning-exit-0", "--show-npages", path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	pages, parseErr := strconv.Atoi(strings.TrimSpace(string(output)))
	if err != nil || parseErr != nil || pages <= 0 {
		log.Printf("[DRAFT_VERIFY] qpdf --show-npages failed: path=%q err=%v parseErr=%v output=%q stderr=%q", path, err, parseErr, string(output), stderr.String())
		fail("unable to read PDF pages")
		return
	}
	source.Pages = pages
	if source.Key != doc.ObjectKey {
		err = s.db.StageArtifact(ctx, store.DocumentArtifact{ObjectKey: source.Key, Kind: store.ArtifactKindConversionResult, OwnerID: doc.ID, SizeBytes: source.Size, SHA256Checksum: source.SHA, OperationID: lease, LeaseExpiresAt: doc.LeaseExpiresAt})
		if err != nil {
			log.Printf("[DRAFT_VERIFY] stage: %v", err)
			return
		}
		defer func() {
			// The transition only applies to this operation's unpublished artifact.
			_, _ = s.db.AbortStagingToDeletePending(context.WithoutCancel(ctx), source.Key, lease, s.nowUTC())
		}()
		if err = uploadVerifiedFileToStore(ctx, objects, source.Key, path, "application/pdf", source.Size); err != nil {
			log.Printf("[DRAFT_VERIFY] upload: %v", err)
			return
		}
	}
	if err = s.db.PublishVerifiedDraftSource(ctx, doc.DraftID, doc.ID, doc.CurrentAttemptID, lease, doc.ExpectedSizeBytes, doc.ExpectedSHA256, time.Time{}, source); err != nil && !errors.Is(err, store.ErrDraftVerificationFenced) {
		log.Printf("[DRAFT_VERIFY] publish source PDF: %v", err)
	}
}

func (s *appServer) handleDraftSourcePDF(w http.ResponseWriter, r *http.Request, docID string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	draft, ok := s.authenticateDraft(w, r)
	if !ok {
		return
	}
	source, err := s.db.GetDraftSourcePDF(r.Context(), draft.ID, docID)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "source PDF unavailable")
		return
	}
	s.serveVerifiedArtifact(w, r, source.Key, source.Size, source.SHA, "inline")
}
