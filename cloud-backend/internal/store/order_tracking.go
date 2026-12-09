package store

import (
	"context"
	"fmt"
	"math"
	"time"

	"xeroxgo/pkg/contracts"
)

type OrderDocumentFault struct {
	DocumentIndex int                 `json:"document_index"`
	Status        contracts.JobStatus `json:"status"`
	Reason        string              `json:"reason,omitempty"`
}

type OrderTrackingSnapshot struct {
	OrderID            string               `json:"order_id"`
	DisplayCode        string               `json:"display_code"`
	Status             contracts.JobStatus  `json:"status"`
	TotalPages         int                  `json:"total_pages"`
	TotalSheets        int                  `json:"total_sheets"`
	Copies             int                  `json:"copies"`
	Duplex             contracts.DuplexMode `json:"duplex"`
	PagesPrinted       int                  `json:"pages_printed"`
	SheetsPrinted      int                  `json:"sheets_printed"`
	TotalDocuments     int                  `json:"total_documents"`
	CompletedDocuments int                  `json:"completed_documents"`
	DocumentFaults     []OrderDocumentFault `json:"document_faults"`
	ErrorReason        string               `json:"error_reason"`
	PricePaise         int64                `json:"price_paise"`
	PINExpiresAt       *time.Time           `json:"pin_expires_at"`
	PINExpired         bool                 `json:"pin_expired"`
	CanStartNewOrder   bool                 `json:"can_start_new_order"`
	SecondsRemaining   int64                `json:"seconds_remaining"`
}

// GetOrderTrackingSnapshot reads the order, checkout session, document and job
// progress state in one statement.
func (s *Store) GetOrderTrackingSnapshot(ctx context.Context, orderID string) (*OrderTrackingSnapshot, error) {
	now := s.AuthoritativeNow()
	rows, err := s.db.QueryContext(ctx, s.rebind(`
SELECT o.order_id,o.display_code,o.status,o.price_paise,o.pin_expires_at_ns,
       `+activeOrderCheckoutSQL+`,
       COALESCE(d.document_index,-1),COALESCE(d.total_pages,0),COALESCE(d.total_sheets,0),
       COALESCE(d.copies,0),COALESCE(d.duplex,''),COALESCE(d.status,''),
       COALESCE(p.pages_printed,0),COALESCE(p.sheets_printed,0),
       CASE WHEN p.status=d.status THEN COALESCE(p.error_reason,'') ELSE '' END
FROM orders o
LEFT JOIN order_documents d ON d.order_id=o.order_id
LEFT JOIN job_progress p ON p.job_id=d.job_id
WHERE o.order_id=?
ORDER BY d.document_index
`), now.UnixNano(), orderID)
	if err != nil {
		return nil, fmt.Errorf("query order tracking: %w", err)
	}
	defer rows.Close()
	result := OrderTrackingSnapshot{DocumentFaults: []OrderDocumentFault{}}
	for rows.Next() {
		var expiry int64
		var activeCheckout bool
		var index, pages, sheets, copies, printedPages, printedSheets int
		var duplex contracts.DuplexMode
		var status contracts.JobStatus
		var reason string
		if err = rows.Scan(&result.OrderID, &result.DisplayCode, &result.Status, &result.PricePaise, &expiry, &activeCheckout, &index, &pages, &sheets, &copies, &duplex, &status, &printedPages, &printedSheets, &reason); err != nil {
			return nil, fmt.Errorf("scan order tracking: %w", err)
		}
		if result.PINExpiresAt == nil && expiry > 0 {
			expires := time.Unix(0, expiry).UTC()
			result.PINExpiresAt = &expires
			remaining := expires.Sub(now)
			result.PINExpired = remaining <= 0
			if remaining > 0 {
				result.SecondsRemaining = int64(math.Ceil(remaining.Seconds()))
			}
		}
		result.CanStartNewOrder = result.Status == contracts.JobStatusCompleted ||
			(result.Status == contracts.JobStatusPendingPayment && result.PINExpired && !activeCheckout)
		if index < 0 {
			continue
		}
		if result.TotalDocuments == 0 {
			result.Copies = copies
			result.Duplex = duplex
		}
		result.TotalDocuments++
		result.TotalPages += pages
		result.TotalSheets += sheets
		result.PagesPrinted += printedPages
		result.SheetsPrinted += printedSheets
		switch status {
		case contracts.JobStatusCompleted:
			result.CompletedDocuments++
		case contracts.JobStatusPausedError, contracts.JobStatusFailedRefundable:
			result.DocumentFaults = append(result.DocumentFaults, OrderDocumentFault{DocumentIndex: index, Status: status, Reason: reason})
			if result.ErrorReason == "" {
				result.ErrorReason = reason
			}
		}
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("read order tracking: %w", err)
	}
	if result.OrderID == "" {
		return nil, nil
	}
	return &result, nil
}
