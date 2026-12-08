package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPostgresDrafts_ConcurrentRevocationAndRLSHardening(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)

	// 1. Verify RLS is enabled on all three new draft tables.
	for _, tbl := range []string{"customer_drafts", "draft_documents", "draft_upload_attempts"} {
		var rlsEnabled bool
		err := s.db.QueryRowContext(ctx, `
SELECT relrowsecurity FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public' AND c.relname = $1;
`, tbl).Scan(&rlsEnabled)
		if err != nil {
			t.Fatalf("check RLS on %s: %v", tbl, err)
		}
		if !rlsEnabled {
			t.Fatalf("expected RLS enabled on %s", tbl)
		}

		// If anon/authenticated roles exist, confirm they have zero privileges (42501).
		for _, role := range []string{"anon", "authenticated"} {
			var roleExists bool
			_ = s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)", role).Scan(&roleExists)
			if !roleExists {
				continue
			}
			var hasPriv bool
			if err := s.db.QueryRowContext(ctx, "SELECT has_table_privilege($1, $2, 'SELECT')", role, tbl).Scan(&hasPriv); err != nil {
				t.Fatalf("check privilege %s on %s: %v", role, tbl, err)
			}
			if hasPriv {
				t.Fatalf("expected role %s to have no SELECT privilege on %s", role, tbl)
			}
		}
	}

	// 2. Concurrent completion/publication vs revocation under PostgreSQL advisory/row locks.
	draftID := "dft_pg_" + time.Now().Format("150405.000000")
	docID := "doc_pg_" + time.Now().Format("150405.000000")
	attID := "att_pg_" + time.Now().Format("150405.000000")
	sha := strings.Repeat("c", 64)

	if _, err := s.CreateCustomerDraft(ctx, draftID, "hash_"+draftID, now, now.Add(DraftLifetime)); err != nil {
		t.Fatalf("CreateCustomerDraft: %v", err)
	}
	if err := s.CreateDraftDocumentAndAttempt(ctx, DraftDocument{
		ID:                    docID,
		DraftID:               draftID,
		OriginalFilename:      "pg.pdf",
		ContentType:           "application/pdf",
		ExpectedSizeBytes:     1024,
		ExpectedSHA256:        sha,
		CurrentAttemptID:      attID,
		ObjectKey:             "drafts/" + draftID + "/" + docID + "/" + attID + "/source",
		ProviderAuthExpiresAt: now.Add(DraftConservativeCleanupHorizon),
	}, now); err != nil {
		t.Fatalf("CreateDraftDocumentAndAttempt: %v", err)
	}
	if _, err := s.EnqueueDraftDocumentVerification(ctx, draftID, docID, attID, now); err != nil {
		t.Fatalf("EnqueueDraftDocumentVerification: %v", err)
	}
	claimed, err := s.ClaimNextDraftVerification(ctx, "lease_pg", 2*time.Minute, now)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimNextDraftVerification: claimed=%+v err=%v", claimed, err)
	}

	var wg sync.WaitGroup
	var pubErr, revErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		pubErr = s.PublishVerifiedDraftSource(ctx, draftID, docID, attID, "lease_pg", 1024, sha, now.Add(1*time.Second))
	}()
	go func() {
		defer wg.Done()
		revErr = s.RevokeDraftDocument(ctx, draftID, docID, now.Add(1*time.Second))
	}()
	wg.Wait()

	if revErr != nil {
		t.Fatalf("RevokeDraftDocument failed: %v", revErr)
	}
	if pubErr != nil && !errors.Is(pubErr, ErrDraftVerificationFenced) {
		t.Fatalf("unexpected PublishVerifiedDraftSource error: %v", pubErr)
	}

	finalDoc, err := s.GetDraftDocumentForOwner(ctx, draftID, docID)
	if err != nil {
		t.Fatalf("GetDraftDocumentForOwner: %v", err)
	}
	if finalDoc.State != DraftDocStateRevoked {
		t.Fatalf("expected final authoritative state REVOKED after concurrent revocation, got %s", finalDoc.State)
	}
}
