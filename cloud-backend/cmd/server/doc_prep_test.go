package main

import (
	"strings"
	"testing"

	"xeroxgo/pkg/contracts"
)

func TestDocPrep_ParseMetadataPrintOptions(t *testing.T) {
	// Valid metadata
	meta := docItemMeta{
		Copies:        4,
		Duplex:        "LONG_EDGE",
		ColorMode:     "COLOR",
		PageRange:     "2-5",
		Orientation:   "PORTRAIT",
		PagesPerSheet: 4,
	}
	opts, err := parseMetadataPrintOptions(meta, true, true, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.Copies != 4 || opts.Duplex != contracts.DuplexLongEdge || opts.ColorMode != "COLOR" ||
		opts.Orientation != "PORTRAIT" || opts.PagesPerSheet != 4 || opts.PageRange != "2-5" {
		t.Fatalf("unexpected parsed options: %+v", opts)
	}

	// Gated color rejected without silent conversion
	if _, err := parseMetadataPrintOptions(meta, false, true, 1); err == nil || !strings.Contains(err.Error(), "color printing is not supported in document 1") {
		t.Fatalf("expected color rejection in document 1, got %v", err)
	}

	// Gated duplex rejected without silent conversion
	if _, err := parseMetadataPrintOptions(meta, true, false, 1); err == nil || !strings.Contains(err.Error(), "duplex") {
		t.Fatalf("expected duplex rejection in document 1, got %v", err)
	}

	// Invalid orientation
	metaInvalidOrient := meta
	metaInvalidOrient.Orientation = "UPSIDE_DOWN"
	_, err = parseMetadataPrintOptions(metaInvalidOrient, true, true, 2)
	if err == nil || !strings.Contains(err.Error(), "invalid orientation \"UPSIDE_DOWN\" in document 2") {
		t.Fatalf("expected orientation error, got %v", err)
	}

	// Invalid nup
	metaInvalidNup := meta
	metaInvalidNup.PagesPerSheet = 8
	_, err = parseMetadataPrintOptions(metaInvalidNup, true, true, 4)
	if err == nil || !strings.Contains(err.Error(), "invalid pages_per_sheet 8 in document 4") {
		t.Fatalf("expected pages_per_sheet error, got %v", err)
	}
}
