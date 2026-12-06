package main

import (
	"context"
	"fmt"
	"strings"

	"xeroxgo/cloud-backend/internal/store"
)

func createTestOrderWithArtifacts(ctx context.Context, st *store.Store, order store.Order) error {
	jobIDs := make([]string, 0, max(1, len(order.Documents)))
	shas := make([]string, 0, max(1, len(order.Documents)))
	if len(order.Documents) == 0 {
		jobIDs = append(jobIDs, order.Command.JobID)
		shas = append(shas, order.Command.SHA256Checksum)
	} else {
		for _, doc := range order.Documents {
			jobIDs = append(jobIDs, doc.JobID)
			shas = append(shas, doc.SHA256Checksum)
		}
	}

	opID := "test_seed_" + order.OrderID
	keysByJob := make(map[string]string, len(jobIDs))
	for i, jid := range jobIDs {
		key := fmt.Sprintf("orders/%s/%s.pdf", order.OrderID, jid)
		sha := strings.TrimSpace(shas[i])
		if sha == "" {
			sha = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		}
		if err := st.StageArtifact(ctx, store.DocumentArtifact{
			ObjectKey:      key,
			Kind:           store.ArtifactKindOrderJobPDF,
			OwnerID:        order.OrderID,
			SizeBytes:      128,
			SHA256Checksum: sha,
			OperationID:    opID,
		}); err != nil {
			return err
		}
		keysByJob[jid] = key
	}

	return st.CreateOrderWithArtifacts(ctx, order, -1, opID, keysByJob)
}
