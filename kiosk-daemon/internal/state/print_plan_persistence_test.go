package state

import (
	"context"
	"testing"

	"xeroxgo/pkg/contracts"
)

func TestPrintPlanFields_PersistenceAndRestartRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, dbPath := newTestStore(t)

	cmd := contracts.PrintJobCommand{
		JobID:           "job-pp-persist-1",
		OrderID:         "ord-pp-persist-1",
		DocumentIndex:   0,
		TotalDocuments:  1,
		KioskID:         "kiosk-01",
		DisplayCode:     "P901",
		DownloadURL:     "https://example.invalid/source.pdf",
		SHA256Checksum:  "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		SourcePageCount: 12,
		PageRange:       "8,3,1-2",
		PagesPerSheet:   2,
		Orientation:     "LANDSCAPE",
		ColorMode:       "COLOR",
		Duplex:          contracts.DuplexLongEdge,
		Copies:          2,
		TotalPages:      2,
		TotalSheets:     2,
		StartFromPage:   1,
	}

	if err := s.SaveJob(ctx, cmd, contracts.JobStatusSpooling); err != nil {
		t.Fatalf("SaveJob failed: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Reopen from disk to simulate daemon restart
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen Open failed: %v", err)
	}
	defer s2.Close()

	got, err := s2.GetIncompleteJob(ctx)
	if err != nil || got == nil {
		t.Fatalf("GetIncompleteJob failed: got=%v err=%v", got, err)
	}
	if got.Command.SourcePageCount != 12 ||
		got.Command.PageRange != "8,3,1-2" ||
		got.Command.PagesPerSheet != 2 ||
		got.Command.Orientation != "LANDSCAPE" {
		t.Fatalf("reloaded command print-plan fields mismatch: %+v", got.Command)
	}

	byOrder, err := s2.GetJobsByOrderID(ctx, "ord-pp-persist-1")
	if err != nil || len(byOrder) != 1 {
		t.Fatalf("GetJobsByOrderID failed: len=%d err=%v", len(byOrder), err)
	}
	if byOrder[0].Command.SourcePageCount != 12 ||
		byOrder[0].Command.PageRange != "8,3,1-2" ||
		byOrder[0].Command.PagesPerSheet != 2 ||
		byOrder[0].Command.Orientation != "LANDSCAPE" {
		t.Fatalf("GetJobsByOrderID print-plan fields mismatch: %+v", byOrder[0].Command)
	}
}
