package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDraftSourcePDFPublication(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "draft-source.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	testDraftSourcePDFPublication(t, s)
}

func TestPostgresDraftSourcePDFPublication(t *testing.T) {
	testDraftSourcePDFPublication(t, getTestPostgresStore(t))
}

func testDraftSourcePDFPublication(t *testing.T, s *Store) {
	ctx := context.Background()
	now := time.Now().UTC()
	suffix := fmt.Sprint(now.UnixNano())
	draftID, docID, attemptID := "dft_"+suffix, "doc_"+suffix, "att_"+suffix
	key := "drafts/" + draftID + "/" + docID + "/" + attemptID + "/source"
	sum := strings.Repeat("c", 64)
	if _, err := s.CreateCustomerDraft(ctx, draftID, "hash_"+suffix, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	doc := DraftDocument{ID: docID, DraftID: draftID, OriginalFilename: "source.png", ExpectedSizeBytes: 1024, ExpectedSHA256: sum, CurrentAttemptID: attemptID, ObjectKey: key}
	if err := s.CreateDraftDocumentAndAttempt(ctx, doc, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueDraftDocumentVerification(ctx, draftID, docID, attemptID, now); err != nil {
		t.Fatal(err)
	}
	const lease = "prepared-lease"
	claimed, err := s.ClaimNextDraftVerification(ctx, lease, time.Minute, now)
	if err != nil || claimed == nil || claimed.ID != docID {
		t.Fatalf("claim: %+v %v", claimed, err)
	}
	source := DraftSourcePDF{Key: "conversions/conv_" + docID + "/att_pdf.pdf", Size: 1024, SHA: sum, Pages: 3}
	if err = s.StageArtifact(ctx, DocumentArtifact{ObjectKey: source.Key, Kind: ArtifactKindConversionResult, OwnerID: docID, OperationID: lease, SizeBytes: source.Size, SHA256Checksum: source.SHA, LeaseExpiresAt: claimed.LeaseExpiresAt}); err != nil {
		t.Fatal(err)
	}
	if err = s.PublishVerifiedDraftSource(ctx, draftID, docID, attemptID, "stale", 1024, sum, now, source); !errors.Is(err, ErrDraftVerificationFenced) {
		t.Fatalf("stale publication: %v", err)
	}
	if _, err = s.GetDraftSourcePDF(ctx, draftID, docID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale artifact visible: %v", err)
	}
	if err = s.PublishVerifiedDraftSource(ctx, draftID, docID, attemptID, lease, 1024, sum, now, source); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetDraftSourcePDF(ctx, draftID, docID)
	if err != nil || got == nil || *got != source {
		t.Fatalf("source PDF: %+v %v", got, err)
	}
	if _, err = s.GetDraftSourcePDF(ctx, "other-owner", docID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("cross-draft source read: %v", err)
	}
	expired := now.Add(time.Hour)
	s.SetNowFunc(func() time.Time { return expired })
	defer s.SetNowFunc(nil)
	if _, err = s.GetDraftSourcePDF(ctx, draftID, docID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired source read: %v", err)
	}
	if err = s.AuthorizeDraftSourcePDFCleanup(ctx, expired); err != nil {
		t.Fatal(err)
	}
	artifact, err := s.GetArtifact(ctx, source.Key)
	if err != nil || artifact.State != ArtifactStateDeletePending {
		t.Fatalf("expiry cleanup: %+v %v", artifact, err)
	}
}
