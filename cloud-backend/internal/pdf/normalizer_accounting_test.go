package pdf

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"xeroxgo/pkg/contracts"
	"xeroxgo/pkg/contracts/printplan"
)

func TestEstimateRequiredSheets_ParityAndEdgeCases(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	// Build a valid 7-page PDF using gs if available (skip parity subprocess part only if gs missing,
	// while still testing EstimateRequiredSheets directly).
	sevenPagePDF := filepath.Join(tmpDir, "seven.pdf")
	if _, err := exec.LookPath("gs"); err == nil {
		psExpr := "1 1 7 { pop showpage } for"
		cmd := exec.Command("gs", "-dBATCH", "-dNOPAUSE", "-q", "-sDEVICE=pdfwrite", "-sOutputFile="+sevenPagePDF, "-c", psExpr)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("failed to build 7-page fixture PDF: %s (%v)", string(out), err)
		}
	}

	cases := []struct {
		name     string
		rawPages int
		opts     NormalizeOptions
		want     int
		wantErr  bool
	}{
		{"1-up simplex 7 pages", 7, NormalizeOptions{Copies: 1, Duplex: contracts.DuplexSimplex, ColorMode: "BW", PagesPerSheet: 1}, 7, false},
		{"2-up simplex 7 pages", 7, NormalizeOptions{Copies: 1, Duplex: contracts.DuplexSimplex, ColorMode: "BW", PagesPerSheet: 2}, 4, false},
		{"4-up simplex 7 pages", 7, NormalizeOptions{Copies: 1, Duplex: contracts.DuplexSimplex, ColorMode: "BW", PagesPerSheet: 4}, 2, false},
		{"6-up simplex 7 pages", 7, NormalizeOptions{Copies: 1, Duplex: contracts.DuplexSimplex, ColorMode: "BW", PagesPerSheet: 6}, 2, false},
		{"6-up duplex odd sides + 3 copies", 7, NormalizeOptions{Copies: 3, Duplex: contracts.DuplexLongEdge, ColorMode: "BW", PagesPerSheet: 6}, 3, false},
		{"selected range 2-6 with 2-up duplex", 7, NormalizeOptions{Copies: 2, Duplex: contracts.DuplexLongEdge, ColorMode: "BW", PageRange: "2-6", PagesPerSheet: 2}, 4, false},
		{"odd-page duplex padding 1-5 1-up", 7, NormalizeOptions{Copies: 1, Duplex: contracts.DuplexLongEdge, ColorMode: "BW", PageRange: "1-5", PagesPerSheet: 1}, 3, false},
		{"invalid page range out of bounds", 7, NormalizeOptions{Copies: 1, Duplex: contracts.DuplexSimplex, ColorMode: "BW", PageRange: "1-9", PagesPerSheet: 1}, 0, true},
		{"unsupported 3-up", 7, NormalizeOptions{Copies: 1, Duplex: contracts.DuplexSimplex, ColorMode: "BW", PagesPerSheet: 3}, 0, true},
		{"unsupported 8-up", 7, NormalizeOptions{Copies: 1, Duplex: contracts.DuplexSimplex, ColorMode: "BW", PagesPerSheet: 8}, 0, true},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := printplan.Build(tc.rawPages, printplan.Options{
				Copies:        tc.opts.Copies,
				Duplex:        tc.opts.Duplex,
				ColorMode:     tc.opts.ColorMode,
				PageRange:     tc.opts.PageRange,
				Orientation:   tc.opts.Orientation,
				PagesPerSheet: tc.opts.PagesPerSheet,
			})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %d sheets", plan.ExpectedTotalPhysicalSheets)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected printplan.Build error: %v", err)
			}
			got := plan.ExpectedTotalPhysicalSheets
			if got != tc.want {
				t.Fatalf("printplan.Build.ExpectedTotalPhysicalSheets = %d, want %d", got, tc.want)
			}
			if _, gsErr := exec.LookPath("gs"); gsErr == nil {
				outPDF := filepath.Join(tmpDir, "norm_"+string(rune('a'+i))+".pdf")
				res, normErr := NormalizeAndCountWithOptions(ctx, sevenPagePDF, outPDF, tc.opts)
				if normErr != nil {
					t.Fatalf("NormalizeAndCountWithOptions failed: %v", normErr)
				}
				if res.TotalSheets != got {
					t.Fatalf("parity mismatch: printplan=%d, NormalizeAndCountWithOptions.TotalSheets=%d", got, res.TotalSheets)
				}
				if res.TotalPages != plan.ContentSidesPerCopy {
					t.Fatalf("parity mismatch: printplan.ContentSidesPerCopy=%d, NormalizeAndCountWithOptions.TotalPages=%d", plan.ContentSidesPerCopy, res.TotalPages)
				}
			}
		})
	}
}
