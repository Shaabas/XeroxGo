package store

import (
	"context"
	"fmt"
	"strings"
)

func createTestOrder(ctx context.Context, s *Store, order Order) error {
	if err := s.CreateOrder(ctx, order); err != nil {
		return err
	}
	return seedOrderArtifactsForTest(ctx, s, order.OrderID)
}

func createTestOrderWithPaperCheck(ctx context.Context, s *Store, order Order, availableStock int) error {
	if err := s.CreateOrderWithPaperCheck(ctx, order, availableStock); err != nil {
		return err
	}
	return seedOrderArtifactsForTest(ctx, s, order.OrderID)
}

func seedOrderArtifactsForTest(ctx context.Context, s *Store, orderID string) error {
	docs, err := s.GetOrderDocuments(ctx, orderID)
	if err != nil {
		return err
	}
	if len(docs) == 0 {
		return nil
	}
	nowNS := int64(1)
	for _, doc := range docs {
		key := strings.TrimSpace(doc.ObjectKey)
		if key == "" {
			key = fmt.Sprintf("orders/%s/%s.pdf", orderID, doc.JobID)
			if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE order_documents SET object_key = ? WHERE job_id = ?;`), key, doc.JobID); err != nil {
				return err
			}
		}
		sha := strings.TrimSpace(doc.SHA256Checksum)
		if sha == "" {
			sha = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		}
		_, err := s.db.ExecContext(ctx, s.rebind(`
INSERT INTO document_artifacts (
	object_key, kind, owner_id, state, size_bytes, sha256_checksum,
	operation_id, lease_expires_at_ns, created_at_ns, updated_at_ns, next_retry_at_ns
) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?, 0)
ON CONFLICT(object_key) DO NOTHING;
`), key, ArtifactKindOrderJobPDF, orderID, ArtifactStateAvailable, 128, sha, "test_seed_"+orderID, nowNS, nowNS)
		if err != nil {
			return err
		}
	}
	return nil
}
