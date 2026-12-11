package printplan

import (
	"fmt"
	"math"
	"reflect"
	"testing"

	"xeroxgo/pkg/contracts"
)

func TestParsePageRange(t *testing.T) {
	tests := []struct {
		name      string
		rangeStr  string
		maxPages  int
		want      []int
		shouldErr bool
	}{
		{"all_empty", "", 4, []int{1, 2, 3, 4}, false},
		{"all_keyword", "ALL", 3, []int{1, 2, 3}, false},
		{"contiguous", "3-6", 8, []int{3, 4, 5, 6}, false},
		{"non_contiguous", "1,3,5,8", 8, []int{1, 3, 5, 8}, false},
		{"combined", "1-3,5,7-8", 8, []int{1, 2, 3, 5, 7, 8}, false},
		{"explicit_order", "8,3,1", 8, []int{8, 3, 1}, false},
		{"duplicate_and_overlapping", "3,1-3,2-4,2", 6, []int{3, 1, 2, 4}, false},
		{"max_int_upper_endpoint", fmt.Sprintf("%d-%d", math.MaxInt-1, math.MaxInt), math.MaxInt, []int{math.MaxInt - 1, math.MaxInt}, false},
		{"reversed_range", "5-2", 8, nil, true},
		{"zero_page", "0", 8, nil, true},
		{"out_of_bounds", "1-9", 8, nil, true},
		{"malformed_comma_only", ",", 8, nil, true},
		{"malformed_empty_segment", "1,,3", 8, nil, true},
		{"malformed_trailing_dash", "1-", 8, nil, true},
		{"malformed_leading_dash", "-3", 8, nil, true},
		{"malformed_double_dash", "1-2-3", 8, nil, true},
		{"non_numeric", "1-abc", 8, nil, true},
		{"invalid_max_pages", "1", 0, nil, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParsePageRange(tc.rangeStr, tc.maxPages)
			if (err != nil) != tc.shouldErr {
				t.Fatalf("ParsePageRange(%q, %d) err = %v, shouldErr = %v", tc.rangeStr, tc.maxPages, err, tc.shouldErr)
			}
			if !tc.shouldErr && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ParsePageRange(%q, %d) = %v, want %v", tc.rangeStr, tc.maxPages, got, tc.want)
			}
		})
	}
}

func TestBuild_AllPagesDoesNotMaterializeSlice(t *testing.T) {
	for _, r := range []string{"", "all", " ALL "} {
		plan, err := Build(1000, Options{
			Copies:        1,
			Duplex:        contracts.DuplexSimplex,
			ColorMode:     "BW",
			PageRange:     r,
			Orientation:   "AUTO",
			PagesPerSheet: 1,
		})
		if err != nil {
			t.Fatalf("Build(%q) unexpected error: %v", r, err)
		}
		if !plan.AllPages {
			t.Fatalf("Build(%q) AllPages = false, want true", r)
		}
		if plan.SelectedPages != nil {
			t.Fatalf("Build(%q) materialized SelectedPages (len=%d), want nil", r, len(plan.SelectedPages))
		}
		if plan.SelectedPageCount != 1000 || plan.ContentSidesPerCopy != 1000 || plan.ExpectedTotalPhysicalSheets != 1000 {
			t.Fatalf("Build(%q) unexpected counts: %+v", r, plan)
		}
	}
}

func TestBuild_CustomRangesAndOrdering(t *testing.T) {
	cases := []struct {
		name             string
		sourcePages      int
		pageRange        string
		nup              int
		wantSelected     []int
		wantSidesPerCopy int
	}{
		{"contiguous_3_6_1up", 8, "3-6", 1, []int{3, 4, 5, 6}, 4},
		{"contiguous_3_6_2up", 8, "3-6", 2, []int{3, 4, 5, 6}, 2},
		{"non_contiguous_1358_4up", 8, "1,3,5,8", 4, []int{1, 3, 5, 8}, 1},
		{"combined_1_3_5_7_8_6up", 8, "1-3,5,7-8", 6, []int{1, 2, 3, 5, 7, 8}, 1},
		{"explicit_order_8_3_1_2up", 8, "8,3,1", 2, []int{8, 3, 1}, 2},
		{"overlapping_dedup", 8, "4-6,5-7,4", 2, []int{4, 5, 6, 7}, 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := Build(tc.sourcePages, Options{
				Copies:        1,
				Duplex:        contracts.DuplexSimplex,
				PageRange:     tc.pageRange,
				PagesPerSheet: tc.nup,
			})
			if err != nil {
				t.Fatalf("Build failed: %v", err)
			}
			if plan.AllPages {
				t.Fatalf("expected AllPages=false for %q", tc.pageRange)
			}
			if !reflect.DeepEqual(plan.SelectedPages, tc.wantSelected) {
				t.Fatalf("SelectedPages = %v, want %v", plan.SelectedPages, tc.wantSelected)
			}
			if plan.SelectedPageCount != len(tc.wantSelected) {
				t.Fatalf("SelectedPageCount = %d, want %d", plan.SelectedPageCount, len(tc.wantSelected))
			}
			if plan.ContentSidesPerCopy != tc.wantSidesPerCopy {
				t.Fatalf("ContentSidesPerCopy = %d, want %d", plan.ContentSidesPerCopy, tc.wantSidesPerCopy)
			}
		})
	}
}

func TestBuild_NupOrientationColorDuplexAndCopies(t *testing.T) {
	// 3 content sides x 2 duplex copies = 4 physical sheets, 6 content sides, 2 unused backs
	for _, duplex := range []contracts.DuplexMode{contracts.DuplexLongEdge, contracts.DuplexShortEdge} {
		plan, err := Build(3, Options{
			Copies:        2,
			Duplex:        duplex,
			ColorMode:     "color",
			Orientation:   "landscape",
			PagesPerSheet: 1,
		})
		if err != nil {
			t.Fatalf("Build(%s) failed: %v", duplex, err)
		}
		if plan.ContentSidesPerCopy != 3 ||
			plan.PhysicalSheetsPerCopy != 2 ||
			plan.ExpectedTotalContentSides != 6 ||
			plan.ExpectedTotalPhysicalSheets != 4 ||
			plan.ExpectedUnusedDuplexBacks != 2 ||
			plan.ColorMode != ColorModeColor ||
			plan.Orientation != OrientationLandscape {
			t.Fatalf("unexpected plan for 3 sides x 2 %s copies: %+v", duplex, plan)
		}
	}

	// Even duplex sides -> 0 unused backs
	evenPlan, err := Build(4, Options{
		Copies:        3,
		Duplex:        contracts.DuplexLongEdge,
		Orientation:   "portrait",
		PagesPerSheet: 1,
	})
	if err != nil {
		t.Fatalf("Build even duplex failed: %v", err)
	}
	if evenPlan.PhysicalSheetsPerCopy != 2 ||
		evenPlan.ExpectedTotalContentSides != 12 ||
		evenPlan.ExpectedTotalPhysicalSheets != 6 ||
		evenPlan.ExpectedUnusedDuplexBacks != 0 ||
		evenPlan.Orientation != OrientationPortrait {
		t.Fatalf("unexpected even duplex plan: %+v", evenPlan)
	}

	// Simplex -> 0 unused backs, all N-up values
	for _, nup := range []int{0, 1, 2, 4, 6} {
		p, err := Build(7, Options{Copies: 2, Duplex: contracts.DuplexSimplex, PagesPerSheet: nup})
		if err != nil {
			t.Fatalf("Build(nup=%d) failed: %v", nup, err)
		}
		if p.ExpectedUnusedDuplexBacks != 0 {
			t.Fatalf("simplex ExpectedUnusedDuplexBacks = %d, want 0", p.ExpectedUnusedDuplexBacks)
		}
		if p.PhysicalSheetsPerCopy != p.ContentSidesPerCopy || p.ExpectedTotalPhysicalSheets != p.ExpectedTotalContentSides {
			t.Fatalf("simplex mismatch: %+v", p)
		}
	}
}

func TestBuild_InvalidSettingsAndOverflow(t *testing.T) {
	badCases := []struct {
		name        string
		sourcePages int
		opts        Options
	}{
		{"zero_source_pages", 0, Options{Copies: 1, Duplex: contracts.DuplexSimplex}},
		{"zero_copies", 4, Options{Copies: 0, Duplex: contracts.DuplexSimplex}},
		{"invalid_nup_3", 4, Options{Copies: 1, Duplex: contracts.DuplexSimplex, PagesPerSheet: 3}},
		{"invalid_orientation", 4, Options{Copies: 1, Duplex: contracts.DuplexSimplex, Orientation: "DIAGONAL"}},
		{"invalid_color", 4, Options{Copies: 1, Duplex: contracts.DuplexSimplex, ColorMode: "CMYK"}},
		{"invalid_duplex", 4, Options{Copies: 1, Duplex: contracts.DuplexMode("QUAD")}},
		{"malformed_custom_comma", 4, Options{Copies: 1, Duplex: contracts.DuplexSimplex, PageRange: ","}},
		{"reversed_range", 4, Options{Copies: 1, Duplex: contracts.DuplexSimplex, PageRange: "3-1"}},
		{"overflow_content_sides", 4, Options{Copies: math.MaxInt / 2, Duplex: contracts.DuplexLongEdge}},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Build(tc.sourcePages, tc.opts); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestBuild_IdentitySelections(t *testing.T) {
	cases := []struct {
		name              string
		pageRange         string
		wantAllPages      bool
		wantSelected      []int
		wantSelectedCount int
	}{
		{"all_keyword", "all", true, nil, 8},
		{"full_range_1_to_8", "1-8", true, nil, 8},
		{"explicit_list_1_to_8", "1,2,3,4,5,6,7,8", true, nil, 8},
		{"reordered_8_then_1_to_7", "8,1-7", false, []int{8, 1, 2, 3, 4, 5, 6, 7}, 8},
		{"subset_1_to_7", "1-7", false, []int{1, 2, 3, 4, 5, 6, 7}, 7},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := Build(8, Options{
				Copies:        1,
				Duplex:        contracts.DuplexSimplex,
				PageRange:     tc.pageRange,
				PagesPerSheet: 1,
			})
			if err != nil {
				t.Fatalf("Build(%q) failed: %v", tc.pageRange, err)
			}
			if plan.AllPages != tc.wantAllPages {
				t.Fatalf("Build(%q) AllPages = %v, want %v", tc.pageRange, plan.AllPages, tc.wantAllPages)
			}
			if !reflect.DeepEqual(plan.SelectedPages, tc.wantSelected) {
				t.Fatalf("Build(%q) SelectedPages = %v, want %v", tc.pageRange, plan.SelectedPages, tc.wantSelected)
			}
			if plan.SelectedPageCount != tc.wantSelectedCount {
				t.Fatalf("Build(%q) SelectedPageCount = %d, want %d", tc.pageRange, plan.SelectedPageCount, tc.wantSelectedCount)
			}
		})
	}
}

func TestValidateCommand(t *testing.T) {
	validBase := func() contracts.PrintJobCommand {
		return contracts.PrintJobCommand{
			JobID:           "job-1",
			OrderID:         "ord-1",
			SourcePageCount: 8,
			PageRange:       "1,3,5,8",
			PagesPerSheet:   2,
			Orientation:     "LANDSCAPE",
			ColorMode:       "COLOR",
			Duplex:          contracts.DuplexLongEdge,
			Copies:          2,
			TotalPages:      2,
			TotalSheets:     2,
		}
	}

	plan, err := ValidateCommand(validBase())
	if err != nil {
		t.Fatalf("ValidateCommand(valid) failed: %v", err)
	}
	if plan.AllPages || !reflect.DeepEqual(plan.SelectedPages, []int{1, 3, 5, 8}) || plan.ContentSidesPerCopy != 2 || plan.ExpectedTotalPhysicalSheets != 2 {
		t.Fatalf("unexpected plan: %+v", plan)
	}

	invalidCases := []struct {
		name   string
		mutate func(*contracts.PrintJobCommand)
	}{
		{"zero_source_page_count", func(c *contracts.PrintJobCommand) { c.SourcePageCount = 0 }},
		{"invalid_pages_per_sheet", func(c *contracts.PrintJobCommand) { c.PagesPerSheet = 3 }},
		{"zero_pages_per_sheet", func(c *contracts.PrintJobCommand) { c.PagesPerSheet = 0 }},
		{"missing_orientation", func(c *contracts.PrintJobCommand) { c.Orientation = "" }},
		{"invalid_orientation", func(c *contracts.PrintJobCommand) { c.Orientation = "DIAGONAL" }},
		{"missing_color_mode", func(c *contracts.PrintJobCommand) { c.ColorMode = "" }},
		{"invalid_color_mode", func(c *contracts.PrintJobCommand) { c.ColorMode = "SEPIA" }},
		{"zero_copies", func(c *contracts.PrintJobCommand) { c.Copies = 0 }},
		{"total_pages_mismatch", func(c *contracts.PrintJobCommand) { c.TotalPages = 3 }},
		{"total_sheets_mismatch", func(c *contracts.PrintJobCommand) { c.TotalSheets = 4 }},
		{"invalid_page_range", func(c *contracts.PrintJobCommand) { c.PageRange = "9-10" }},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := validBase()
			tc.mutate(&cmd)
			if _, err := ValidateCommand(cmd); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}
