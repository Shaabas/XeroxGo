package main

import (
	"fmt"
	"net/http"
	"strings"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/pricing"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/pkg/contracts"
	"xeroxgo/pkg/contracts/printplan"
)

// docItemMeta describes optional per-document settings in multi-file upload metadata JSON.
type docItemMeta struct {
	Copies        int         `json:"copies"`
	Duplex        interface{} `json:"duplex"`
	ColorMode     string      `json:"color_mode"`
	PaperSize     string      `json:"paper_size"`
	PageRange     string      `json:"page_range"`
	Orientation   string      `json:"orientation"`
	PagesPerSheet int         `json:"pages_per_sheet"`
	Nup           int         `json:"nup"`
}

// docPrintOptions holds parsed and validated print settings for a single document.
type docPrintOptions struct {
	Copies        int
	Duplex        contracts.DuplexMode
	ColorMode     string
	PageRange     string
	Orientation   string
	PagesPerSheet int
}

// parseMetadataPrintOptions parses and validates print options from a multi-file metadata item.
func parseMetadataPrintOptions(meta docItemMeta, colorEnabled bool, duplexEnabled bool, docIndex int) (docPrintOptions, error) {
	opts := docPrintOptions{
		Copies:        1,
		Duplex:        contracts.DuplexSimplex,
		ColorMode:     "BW",
		PageRange:     strings.TrimSpace(meta.PageRange),
		Orientation:   "AUTO",
		PagesPerSheet: 1,
	}

	if meta.Duplex != nil {
		switch v := meta.Duplex.(type) {
		case bool:
			if v {
				opts.Duplex = contracts.DuplexLongEdge
			}
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed != "" {
				switch strings.ToUpper(trimmed) {
				case string(contracts.DuplexSimplex), "SINGLE", "SINGLE-SIDED", "FALSE":
					opts.Duplex = contracts.DuplexSimplex
				case string(contracts.DuplexLongEdge), "LONG_EDGE", "DUPLEX", "DOUBLE", "DOUBLE-SIDED", "TRUE":
					opts.Duplex = contracts.DuplexLongEdge
				case string(contracts.DuplexShortEdge), "SHORT_EDGE":
					opts.Duplex = contracts.DuplexShortEdge
				default:
					return opts, fmt.Errorf("invalid duplex mode %q in document %d", v, docIndex)
				}
			}
		default:
			return opts, fmt.Errorf("invalid duplex mode in document %d", docIndex)
		}
	}
	if opts.Duplex != contracts.DuplexSimplex && !duplexEnabled {
		return opts, fmt.Errorf("double-sided (duplex) printing is not supported in document %d", docIndex)
	}

	if meta.Copies >= 1 && meta.Copies <= 999 {
		opts.Copies = meta.Copies
	}

	paperSize := strings.TrimSpace(meta.PaperSize)
	if paperSize != "" && !strings.EqualFold(paperSize, "A4") {
		return opts, fmt.Errorf("unsupported paper_size %q in document %d: only A4 is supported", meta.PaperSize, docIndex)
	}

	colorMode := strings.ToUpper(strings.TrimSpace(meta.ColorMode))
	if colorMode == "COLOR" {
		if !colorEnabled {
			return opts, fmt.Errorf("color printing is not supported in document %d", docIndex)
		}
		opts.ColorMode = "COLOR"
	} else if colorMode != "" && colorMode != "BW" && colorMode != "B&W" && colorMode != "MONOCHROME" {
		return opts, fmt.Errorf("invalid color_mode %q in document %d", meta.ColorMode, docIndex)
	}

	if meta.Orientation != "" {
		orient := strings.ToUpper(strings.TrimSpace(meta.Orientation))
		if orient != "AUTO" && orient != "PORTRAIT" && orient != "LANDSCAPE" {
			return opts, fmt.Errorf("invalid orientation %q in document %d: only AUTO, PORTRAIT, and LANDSCAPE are supported", meta.Orientation, docIndex)
		}
		opts.Orientation = orient
	}

	nup := meta.PagesPerSheet
	if nup <= 0 && meta.Nup > 0 {
		nup = meta.Nup
	}
	if nup > 0 {
		if nup != 1 && nup != 2 && nup != 4 && nup != 6 {
			return opts, fmt.Errorf("invalid pages_per_sheet %d in document %d: only 1, 2, 4, and 6 are supported", nup, docIndex)
		}
		opts.PagesPerSheet = nup
	}

	return opts, nil
}

const (
	// maxDocumentSizeBytes is the canonical maximum document size (50,000,000 bytes = 50 MB),
	// matching the object store limit.
	maxDocumentSizeBytes int64 = objectstore.MaxObjectSizeBytes

	// maxDocumentMultipartRequestBytes is the bounded HTTP multipart request budget (50 MiB),
	// leaving headroom for multipart boundaries and form fields around a 50,000,000-byte document.
	maxDocumentMultipartRequestBytes int64 = 50 * 1024 * 1024

	// maxDocumentMultipartMemoryBytes is the ParseMultipartForm in-memory threshold (1 MiB);
	// larger multipart parts spill to temporary disk storage instead of pinning 50 MiB in RAM.
	maxDocumentMultipartMemoryBytes int64 = 1 * 1024 * 1024
)

func parseDocumentMultipartRequest(w http.ResponseWriter, r *http.Request) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxDocumentMultipartRequestBytes)
	return r.ParseMultipartForm(maxDocumentMultipartMemoryBytes)
}

// calculatePlanPricePaise calculates authoritative total price in integer paise using the canonical pricing calculator.
func calculatePlanPricePaise(pricingConfig store.PricingConfig, plan printplan.Plan) (int64, error) {
	isDuplex := plan.Duplex == contracts.DuplexLongEdge || plan.Duplex == contracts.DuplexShortEdge
	isColor := plan.ColorMode == printplan.ColorModeColor
	return pricing.CalculateDocumentPricePaise(pricingConfig, plan.ContentSidesPerCopy, isColor, isDuplex, plan.Copies)
}
