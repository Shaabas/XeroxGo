package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
	"xeroxgo/cloud-backend/internal/pricing"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/cloud-backend/internal/ws"
	"xeroxgo/pkg/contracts"
	"xeroxgo/pkg/contracts/printplan"
)

type serverConfig struct {
	addr                      string
	dbPath                    string
	jobsDir                   string
	devMode                   bool
	duplexEnabled             bool
	colorEnabled              bool
	policy                    *contracts.ProductCapabilityPolicy
	kioskSecret               []byte
	proxySecret               string
	publicURL                 string
	independentUploadsEnabled bool
}

type appServer struct {
	cfg                       *serverConfig
	db                        *store.Store
	hub                       *ws.Hub
	objStore                  objectstore.Store
	objStoreMu                sync.Mutex
	directUploads             atomic.Int32
	assetsStore               objectstore.Store
	assetsStoreMu             sync.Mutex
	reconcileMu               sync.Mutex
	reconcileQueue            []reconcileCursor
	reconcileAssetsQueue      []reconcileCursor
	retentionCycleBudget      time.Duration
	convWake                  chan struct{}
	pinLimiter                *PINRateLimiter
	loginLimiter              *loginRateLimiter
	loginLimiterOnce          sync.Once
	beforeReserveCommitFn     func()
	beforeFinalAvailabilityFn func()
}

func (s *appServer) nowUTC() time.Time {
	if s != nil && s.db != nil {
		return s.db.AuthoritativeNow()
	}
	return time.Now().UTC()
}

func (app *appServer) policy() contracts.ProductCapabilityPolicy {
	if app != nil && app.cfg != nil && app.cfg.policy != nil {
		return *app.cfg.policy
	}
	pol := contracts.DefaultDemoProductPolicy()
	if app != nil && app.cfg != nil {
		if app.cfg.duplexEnabled {
			pol.AllowDuplex = true
		}
		if app.cfg.colorEnabled {
			pol.AllowColor = true
		}
	}
	return pol
}

func (s *appServer) getBaseURL(r *http.Request) string {
	if s != nil && s.cfg != nil && s.cfg.publicURL != "" {
		return s.cfg.publicURL
	}
	devMode := s != nil && s.cfg != nil && s.cfg.devMode
	if envURL := strings.TrimSpace(os.Getenv("XEROXGO_PUBLIC_URL")); envURL != "" {
		if resolved, err := resolvePublicURL(envURL, devMode); err == nil && resolved != "" {
			return resolved
		}
	}
	if !devMode {
		return ""
	}
	scheme := "https"
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = proto
	} else if r.TLS != nil {
		scheme = "https"
	} else if strings.HasPrefix(r.Host, "127.0.0.1") || strings.HasPrefix(r.Host, "localhost") {
		scheme = "http"
	}
	host := r.Host
	if host == "" {
		host = "127.0.0.1:8080"
	}
	return fmt.Sprintf("%s://%s", scheme, host)
}

func randomHex(bytesLen int) (string, error) {
	b := make([]byte, bytesLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func randomDisplayCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(10000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%04d", n.Int64()), nil
}

func (s *appServer) generateUniquePIN(ctx context.Context, kioskID string) (string, error) {
	if s.db == nil {
		return randomDisplayCode()
	}
	for attempt := 0; attempt < 25; attempt++ {
		pin, err := randomDisplayCode()
		if err != nil {
			return "", fmt.Errorf("generate pin: %w", err)
		}
		inUse, err := s.db.IsPINInUse(ctx, kioskID, pin, time.Now())
		if err != nil {
			return "", fmt.Errorf("check pin collision: %w", err)
		}
		if !inUse {
			return pin, nil
		}
	}
	return "", errors.New("unable to generate unique PIN after max attempts")
}

// customerPINValidity defines the exact 10-minute lifetime of mobile-issued unpaid PINs.
const customerPINValidity = 10 * time.Minute

func (s *appServer) createOrderWithArtifactsAndPINRetry(ctx context.Context, order *store.Order, maxAttempts, availableStock int, operationID string, objectKeysByJobID map[string]string, submission *store.DraftSubmission) error {
	if s.db == nil {
		return errors.New("database not initialized")
	}
	if maxAttempts < 1 {
		maxAttempts = 25
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		pin, err := randomDisplayCode()
		if err != nil {
			return fmt.Errorf("generate pin: %w", err)
		}
		order.Command.DisplayCode = pin
		if submission != nil {
			err = s.db.FinalizeDraftSubmission(ctx, submission, *order, availableStock, operationID, objectKeysByJobID, customerPINValidity)
		} else {
			err = s.db.CreateOrderWithArtifacts(ctx, *order, availableStock, operationID, objectKeysByJobID)
		}
		if err == nil {
			return nil
		}
		if errors.Is(err, store.ErrPINCollision) {
			continue
		}
		return err
	}
	return errors.New("unable to reserve unique PIN after maximum collision retries")
}

func (s *appServer) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok",
	})
}

func parseDuplex(val interface{}) contracts.DuplexMode {
	if val == nil {
		return contracts.DuplexSimplex
	}
	switch v := val.(type) {
	case bool:
		if v {
			return contracts.DuplexLongEdge
		}
		return contracts.DuplexSimplex
	case string:
		upper := strings.ToUpper(strings.TrimSpace(v))
		switch upper {
		case string(contracts.DuplexLongEdge), "TRUE", "DUPLEX", "DOUBLE", "DOUBLE-SIDED", "LONG_EDGE":
			return contracts.DuplexLongEdge
		case string(contracts.DuplexShortEdge), "SHORT_EDGE":
			return contracts.DuplexShortEdge
		default:
			return contracts.DuplexSimplex
		}
	default:
		return contracts.DuplexSimplex
	}
}

type orderSource struct {
	draftDocumentID string
}

type orderProcessingError struct {
	status   int
	message  string
	code     string
	stage    string
	docIndex int
}

func (s *appServer) processOrder(ctx context.Context, kioskID string, sources []orderSource, metaItems []docItemMeta, submission *store.DraftSubmission) *orderProcessingError {
	if submission == nil {
		return &orderProcessingError{status: http.StatusBadRequest, code: "SUBMISSION_CONFLICT", message: "draft submission is required", stage: "early_feasibility", docIndex: -1}
	}
	pricing, err := s.db.GetPricing(ctx)
	if err != nil {
		return &orderProcessingError{status: http.StatusInternalServerError, message: "pricing unavailable: " + err.Error()}
	}
	productPolicy := s.policy()
	colorEnabled := pricing.ColorEnabled && productPolicy.AllowColor
	duplexEnabled := productPolicy.AllowDuplex

	orderHex, err := randomHex(12)
	if err != nil {
		return &orderProcessingError{status: http.StatusInternalServerError, message: "failed to generate order id"}
	}
	orderID := "ord_" + orderHex

	if _, err := s.getObjectStore(); err != nil {
		return &orderProcessingError{status: http.StatusServiceUnavailable, message: "document storage unavailable"}
	}

	opHex, err := randomHex(16)
	if err != nil {
		return &orderProcessingError{status: http.StatusInternalServerError, message: "failed to generate operation id"}
	}
	operationID := "op_" + opHex
	objectKeysByJobID := make(map[string]string, len(sources))

	var docs []store.OrderDocument
	var totalOrderPricePaise int64
	var totalOrderPages int
	var totalOrderSheets int
	totalActualUploadedBytes := int64(0)
	anyColor := false

	isMultiFile := len(sources) > 1

	type preloadedDraftDoc struct {
		doc       *store.DraftDocument
		sourcePDF *store.DraftSourcePDF
		opts      docPrintOptions
		plan      printplan.Plan
	}
	preloadedDocs := make([]preloadedDraftDoc, len(sources))
	estimatedTotalSheets := 0
	for idx, source := range sources {
		doc, lookupErr := s.db.GetDraftDocumentForOwner(ctx, submission.DraftID, source.draftDocumentID)
		if errors.Is(lookupErr, store.ErrDraftDocumentNotFound) || (lookupErr == nil && doc.State != store.DraftDocStateVerifiedSource) {
			return &orderProcessingError{status: http.StatusConflict, code: "SOURCE_UNAVAILABLE", message: "verified source is unavailable", stage: "early_feasibility", docIndex: idx}
		}
		if lookupErr != nil {
			return &orderProcessingError{status: http.StatusServiceUnavailable, code: "TEMPORARY_UNAVAILABLE", message: "source lookup unavailable", stage: "early_feasibility", docIndex: idx}
		}
		if doc.ActualSizeBytes <= 0 || doc.ActualSizeBytes > maxDocumentSizeBytes || !isValidSHA256Hex(doc.ActualSHA256) {
			return &orderProcessingError{status: http.StatusConflict, code: "SOURCE_INTEGRITY", message: "verified source failed integrity check", stage: "early_feasibility", docIndex: idx}
		}
		sourcePDF, sourceErr := s.db.GetDraftSourcePDF(ctx, submission.DraftID, doc.ID)
		if errors.Is(sourceErr, sql.ErrNoRows) {
			return &orderProcessingError{status: http.StatusConflict, code: "SOURCE_UNAVAILABLE", message: "verified source PDF is unavailable", stage: "early_feasibility", docIndex: idx}
		}
		if sourceErr != nil {
			return &orderProcessingError{status: http.StatusServiceUnavailable, code: "TEMPORARY_UNAVAILABLE", message: "verified source PDF lookup unavailable", stage: "early_feasibility", docIndex: idx}
		}
		if sourcePDF.Size <= 0 || sourcePDF.Size > maxDocumentSizeBytes || !isValidSHA256Hex(sourcePDF.SHA) || sourcePDF.Pages <= 0 {
			return &orderProcessingError{status: http.StatusConflict, code: "SOURCE_INTEGRITY", message: "verified source PDF failed integrity check", stage: "early_feasibility", docIndex: idx}
		}
		docNum := idx + 1
		if !isMultiFile && len(metaItems) == 0 {
			docNum = 0
		}
		if idx >= len(metaItems) {
			return &orderProcessingError{status: http.StatusBadRequest, code: "INVALID_DOCUMENT_SETTINGS", message: "document print options missing", stage: "early_feasibility", docIndex: idx}
		}
		docOpts, optErr := parseMetadataPrintOptions(metaItems[idx], colorEnabled, duplexEnabled, docNum)
		if optErr != nil {
			return &orderProcessingError{status: http.StatusBadRequest, code: "INVALID_DOCUMENT_SETTINGS", message: optErr.Error(), stage: "early_feasibility", docIndex: idx}
		}
		plan, sheetErr := printplan.Build(sourcePDF.Pages, printplan.Options{
			Copies:        docOpts.Copies,
			Duplex:        docOpts.Duplex,
			ColorMode:     docOpts.ColorMode,
			PageRange:     docOpts.PageRange,
			Orientation:   docOpts.Orientation,
			PagesPerSheet: docOpts.PagesPerSheet,
		})
		if sheetErr != nil {
			return &orderProcessingError{status: http.StatusBadRequest, code: "INVALID_DOCUMENT_SETTINGS", message: sheetErr.Error(), stage: "early_feasibility", docIndex: idx}
		}
		docSheets := plan.ExpectedTotalPhysicalSheets
		if docSheets > math.MaxInt-estimatedTotalSheets {
			return &orderProcessingError{status: http.StatusBadRequest, code: "INVALID_DOCUMENT_SETTINGS", message: "total sheet count overflow", stage: "early_feasibility", docIndex: idx}
		}
		estimatedTotalSheets += docSheets
		preloadedDocs[idx] = preloadedDraftDoc{doc: doc, sourcePDF: sourcePDF, opts: docOpts, plan: plan}
	}

	availableStock, condErr, verErr := s.checkPrinterConditionContext(ctx, kioskID)
	if verErr != nil {
		return &orderProcessingError{status: http.StatusServiceUnavailable, code: "TEMPORARY_UNAVAILABLE", message: "failed to verify kiosk readiness", stage: "early_feasibility", docIndex: -1}
	}
	if condErr != nil {
		return &orderProcessingError{status: condErr.StatusCode, code: condErr.Code, message: condErr.Message, stage: "early_feasibility", docIndex: -1}
	}
	committedSheets, cErr := s.db.GetCommittedPaperSheets(ctx, kioskID, "", s.nowUTC())
	if cErr != nil {
		return &orderProcessingError{status: http.StatusServiceUnavailable, code: "TEMPORARY_UNAVAILABLE", message: "failed to verify remaining kiosk paper", stage: "early_feasibility", docIndex: -1}
	}
	if availableStock-committedSheets < estimatedTotalSheets {
		return &orderProcessingError{status: http.StatusConflict, code: "INSUFFICIENT_PAPER", message: "not enough paper is available for this order; try a smaller order or another kiosk", stage: "early_feasibility", docIndex: -1}
	}

	for idx := range sources {
		preloaded := preloadedDocs[idx]
		doc := preloaded.doc
		sourcePDF := preloaded.sourcePDF
		docOpts := preloaded.opts
		plan := preloaded.plan
		originalFilename := doc.OriginalFilename

		totalActualUploadedBytes += sourcePDF.Size
		if totalActualUploadedBytes > maxDocumentSizeBytes {
			return &orderProcessingError{status: http.StatusRequestEntityTooLarge, code: "DOCUMENT_TOO_LARGE", message: "combined order documents exceed 50 MB limit", stage: "early_feasibility", docIndex: idx}
		}

		docPrice, priceErr := calculatePlanPricePaise(pricing, plan)
		if priceErr != nil {
			return &orderProcessingError{status: http.StatusBadRequest, code: "INVALID_DOCUMENT_SETTINGS", message: fmt.Sprintf("failed to calculate price for %q: %v", originalFilename, priceErr), stage: "pricing", docIndex: idx}
		}

		jobHex, err := randomHex(12)
		if err != nil {
			return &orderProcessingError{status: http.StatusInternalServerError, code: "TEMPORARY_UNAVAILABLE", message: "failed to generate job id", stage: "acceptance", docIndex: idx}
		}
		jobID := "job_" + jobHex
		objectKeysByJobID[jobID] = sourcePDF.Key
		jobDownloadURL := fmt.Sprintf("/api/k/%s/orders/%s/jobs/%s/pdf", kioskID, orderID, jobID)

		orderDoc := store.OrderDocument{
			JobID:            jobID,
			OrderID:          orderID,
			DocumentIndex:    idx,
			OriginalFilename: originalFilename,
			DownloadURL:      jobDownloadURL,
			ObjectKey:        sourcePDF.Key,
			SHA256Checksum:   sourcePDF.SHA,
			SourcePageCount:  sourcePDF.Pages,
			TotalPages:       plan.ContentSidesPerCopy,
			TotalSheets:      plan.ExpectedTotalPhysicalSheets,
			Copies:           plan.Copies,
			Duplex:           plan.Duplex,
			ColorMode:        plan.ColorMode,
			PageRange:        docOpts.PageRange,
			Orientation:      plan.Orientation,
			PagesPerSheet:    plan.PagesPerSheet,
			PricePaise:       docPrice,
			Status:           contracts.JobStatusPendingPayment,
		}
		docs = append(docs, orderDoc)
		totalOrderPricePaise += docPrice
		totalOrderPages += plan.ContentSidesPerCopy
		totalOrderSheets += plan.ExpectedTotalPhysicalSheets

		if plan.ColorMode == printplan.ColorModeColor {
			anyColor = true
		}
	}

	overallColor := "BW"
	if anyColor {
		overallColor = "COLOR"
	}

	claimToken, err := randomHex(32)
	if err != nil {
		return &orderProcessingError{status: http.StatusInternalServerError, message: "failed to generate recovery credential"}
	}

	cmd := docs[0].Command(kioskID, "", len(docs))

	order := store.Order{
		OrderID:     orderID,
		Command:     cmd,
		Status:      contracts.JobStatusPendingPayment,
		PricePaise:  totalOrderPricePaise,
		ColorMode:   overallColor,
		TotalPages:  totalOrderPages,
		TotalSheets: totalOrderSheets,
		Documents:   docs,
		ClaimToken:  claimToken,
	}

	if s.beforeFinalAvailabilityFn != nil {
		s.beforeFinalAvailabilityFn()
	}

	// Validate fresh kiosk/printer health and estimated paper stock before issuing PIN,
	// serialized per kiosk against downward calibration until durable order/PIN reservation completes.
	unlockReserve := s.lockKioskReservation(kioskID)
	availableStock, condErr = s.checkPrinterCondition(kioskID)
	if condErr != nil {
		unlockReserve()
		return &orderProcessingError{status: condErr.StatusCode, message: condErr.Message, code: condErr.Code, stage: "final_availability", docIndex: -1}
	}

	if s.beforeReserveCommitFn != nil {
		s.beforeReserveCommitFn()
	}

	if err := s.createOrderWithArtifactsAndPINRetry(ctx, &order, 25, availableStock, operationID, objectKeysByJobID, submission); err != nil {
		unlockReserve()
		if errors.Is(err, store.ErrInsufficientPaper) {
			return &orderProcessingError{status: http.StatusConflict, message: "not enough paper is available for this order; try a smaller order or another kiosk", code: "INSUFFICIENT_PAPER", stage: "paper_reservation", docIndex: -1}
		}
		if errors.Is(err, store.ErrDraftExpired) {
			return &orderProcessingError{status: http.StatusGone, message: "draft expired", code: "DRAFT_EXPIRED", stage: "paper_reservation", docIndex: -1}
		}
		if errors.Is(err, store.ErrDraftSubmissionConflict) {
			return &orderProcessingError{status: http.StatusConflict, message: "draft or submission is no longer eligible", code: "SUBMISSION_CONFLICT", stage: "paper_reservation", docIndex: -1}
		}
		log.Printf("[UPLOAD] Failed to persist reserved order: %v", err)
		return &orderProcessingError{status: http.StatusInternalServerError, message: "failed to reserve paper and issue PIN", code: "TEMPORARY_UNAVAILABLE", stage: "paper_reservation", docIndex: -1}
	}
	unlockReserve()
	return nil
}

func (s *appServer) handleKioskDownloadPDF(w http.ResponseWriter, r *http.Request, kioskID, orderID, jobID string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.cfg == nil || len(s.cfg.kioskSecret) == 0 {
		http.Error(w, "kiosk authentication not configured", http.StatusServiceUnavailable)
		return
	}
	if !s.verifyKioskAuth(w, r) {
		return
	}

	doc, art, err := s.db.AuthorizeKioskJobDownload(r.Context(), kioskID, orderID, jobID, s.nowUTC())
	if err != nil {
		if errors.Is(err, store.ErrDownloadForbidden) {
			http.Error(w, "download forbidden", http.StatusForbidden)
			return
		}
		http.Error(w, "document artifact unavailable", http.StatusNotFound)
		return
	}

	s.serveVerifiedArtifact(w, r, doc.ObjectKey, art.SizeBytes, doc.SHA256Checksum, "")
}

func (s *appServer) handleOrderStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	prefix := "/api/orders/"
	suffix := "/status"
	if !strings.HasPrefix(r.URL.Path, prefix) || !strings.HasSuffix(r.URL.Path, suffix) {
		http.NotFound(w, r)
		return
	}
	orderID := strings.TrimPrefix(r.URL.Path, prefix)
	orderID = strings.TrimSuffix(orderID, suffix)
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		http.Error(w, "order id required", http.StatusBadRequest)
		return
	}

	setNoCacheHeaders(w)
	if s.db == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "order status unavailable")
		return
	}
	snapshot, err := s.db.GetOrderTrackingSnapshot(r.Context(), orderID)
	if err != nil {
		log.Printf("[ORDER_STATUS] %v", err)
		writeJSONError(w, http.StatusServiceUnavailable, "order status unavailable")
		return
	}
	if snapshot == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(snapshot)
}

// initPricing ensures database has pricing configured before serving traffic.
// Default tariff seeding is strictly restricted to an explicitly unconfigured,
// genuinely new local SQLite database in dev mode.
// PostgreSQL databases, existing databases (even with zero orders), database connectivity failures,
// query errors, and invalid existing rows MUST fail closed and never seed or rewrite tariffs automatically.
func initPricing(ctx context.Context, s *store.Store, isPostgres bool, devMode bool, isNewSQLite bool) error {
	if s == nil {
		return fmt.Errorf("pricing initialization: store is nil")
	}

	_, err := s.GetPricing(ctx)
	if err == nil {
		// Valid pricing exists. Never overwrite existing tariffs or color_enabled.
		return nil
	}

	// Fail closed on connectivity failures, canceled contexts, or invalid/corrupted existing rows
	if !errors.Is(err, store.ErrPricingNotConfigured) {
		return fmt.Errorf("pricing check failed closed: %w", err)
	}

	// Never seed or rewrite PostgreSQL tariff records automatically, even when dev mode is enabled.
	if isPostgres || s.Dialect() != "sqlite" {
		return fmt.Errorf("pricing unconfigured in PostgreSQL database: manual operator configuration required (%w)", err)
	}

	// For SQLite, default seeding is only allowed in dev mode.
	if !devMode {
		return fmt.Errorf("pricing unconfigured in production SQLite database: %w", err)
	}

	// An existing unconfigured SQLite database must fail closed, even if it contains no orders.
	if !isNewSQLite {
		return fmt.Errorf("pricing unconfigured in existing SQLite database: manual configuration required (%w)", err)
	}

	// Allow default seeding only for an explicitly unconfigured, newly created local SQLite database.
	// Verify pricing table has 0 rows and orders table has 0 rows.
	var pricingRows int
	if countErr := s.DB().QueryRowContext(ctx, "SELECT COUNT(1) FROM pricing;").Scan(&pricingRows); countErr != nil {
		return fmt.Errorf("failed to check pricing table row count: %w", countErr)
	}
	if pricingRows > 0 {
		return fmt.Errorf("pricing table has %d rows but GetPricing failed: failing closed", pricingRows)
	}

	// An error from SELECT COUNT(1) FROM orders must cause immediate failure, not be ignored.
	var orderRows int
	if orderErr := s.DB().QueryRowContext(ctx, "SELECT COUNT(1) FROM orders;").Scan(&orderRows); orderErr != nil {
		return fmt.Errorf("failed to check orders table row count: %w", orderErr)
	}
	if orderRows > 0 {
		return fmt.Errorf("pricing missing in SQLite database with %d orders: failing closed", orderRows)
	}

	def := pricing.DefaultTariff()
	if setErr := s.SetDetailedPricing(ctx, def.BWSimplexPricePaise, def.BWDuplexPricePaise, def.ColorSimplexPricePaise, def.ColorDuplexPricePaise, def.ColorEnabled); setErr != nil {
		return fmt.Errorf("failed to initialize default dev pricing: %w", setErr)
	}
	log.Printf("[INFO] Initialized default canonical pricing for newly created local SQLite database")
	return nil
}

func resolveKioskSecret(kioskSecretEnv string, devMode bool) ([]byte, error) {
	if kioskSecretEnv == "" {
		if devMode {
			return []byte("dev_kiosk_secret_32_bytes_long_1234"), nil
		}
		return nil, errors.New("XEROXGO_KIOSK_SECRET required in production mode")
	}
	return []byte(kioskSecretEnv), nil
}

func resolveProxySecret(proxySecretEnv string, devMode bool) (string, error) {
	trimmed := strings.TrimSpace(proxySecretEnv)
	if trimmed == "" {
		if devMode {
			return "", nil
		}
		return "", errors.New("XEROXGO_PROXY_SECRET required in production mode")
	}
	return trimmed, nil
}

func resolvePublicURL(publicURLEnv string, devMode bool) (string, error) {
	trimmed := strings.TrimSpace(publicURLEnv)
	if trimmed == "" {
		if devMode {
			return "", nil
		}
		return "", errors.New("XEROXGO_PUBLIC_URL required in production mode")
	}
	if strings.ContainsAny(trimmed, "?#") {
		return "", errors.New("XEROXGO_PUBLIC_URL must not contain query or fragment")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid XEROXGO_PUBLIC_URL: %w", err)
	}
	if u.User != nil {
		return "", errors.New("XEROXGO_PUBLIC_URL must not contain credentials")
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", errors.New("XEROXGO_PUBLIC_URL must have a valid host")
	}
	if u.Path != "" && u.Path != "/" {
		return "", errors.New("XEROXGO_PUBLIC_URL must not contain a non-root path")
	}
	if !devMode {
		if !strings.EqualFold(u.Scheme, "https") {
			return "", errors.New("XEROXGO_PUBLIC_URL must use https scheme in production mode")
		}
		return "https://" + u.Host, nil
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", errors.New("XEROXGO_PUBLIC_URL must use http or https scheme")
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host, nil
}

func main() {
	addrFlag := flag.String("addr", "", "Server listen address (overrides XEROXGO_CLOUD_ADDR / PORT)")
	flag.Parse()

	addr := strings.TrimSpace(*addrFlag)
	if addr == "" {
		addr = os.Getenv("XEROXGO_CLOUD_ADDR")
	}
	if addr == "" {
		if p := os.Getenv("PORT"); p != "" {
			addr = ":" + p
		} else {
			addr = ":8080"
		}
	}

	dbPath := os.Getenv("DATABASE_URL")
	if dbPath == "" {
		dbPath = os.Getenv("XEROXGO_CLOUD_DB")
	}
	if dbPath == "" {
		dbPath = "./data/xeroxgo-cloud.db"
	}

	jobsDir := os.Getenv("XEROXGO_JOBS_DIR")
	if jobsDir == "" {
		jobsDir = "./data/jobs"
	}

	devMode := os.Getenv("XEROXGO_DEV_MODE") == "1" || os.Getenv("DEV_MODE") == "1"

	isPostgres := strings.HasPrefix(dbPath, "postgres://") || strings.HasPrefix(dbPath, "postgresql://")
	isNewSQLite := false
	if !isPostgres {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
			log.Fatalf("failed to create db directory: %v", err)
		}
		if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
			isNewSQLite = true
		}
	}
	if err := os.MkdirAll(jobsDir, 0700); err != nil {
		log.Fatalf("failed to create jobs directory: %v", err)
	}

	storeDB, err := store.Open(dbPath)
	if err != nil {
		log.Fatalf("failed to open cloud database: %v", err)
	}
	defer storeDB.Close()

	ctx := context.Background()
	if err := initPricing(ctx, storeDB, isPostgres, devMode, isNewSQLite); err != nil {
		log.Fatalf("failed to initialize pricing: %v", err)
	}

	// Initialize default promo ads & bootstrap admin user
	bootstrapCtx, bootstrapCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer bootstrapCancel()
	if err := storeDB.SeedDefaultAds(bootstrapCtx); err != nil {
		log.Printf("[WARN] Failed to seed default ads: %v", err)
	}
	hasAdmin, err := storeDB.HasAnyAdmin(bootstrapCtx)
	if err != nil {
		log.Fatalf("Fatal: failed to check administrator accounts: %v", err)
	}
	if !hasAdmin {
		adminUser := strings.TrimSpace(os.Getenv("XEROXGO_ADMIN_USER"))
		if adminUser == "" {
			adminUser = "admin"
		}
		adminPass := os.Getenv("XEROXGO_ADMIN_PASSWORD")
		if adminPass == "" {
			log.Fatalf("Fatal: no administrator exists and XEROXGO_ADMIN_PASSWORD is not set")
		}
		if err := storeDB.BootstrapStaffAdmin(bootstrapCtx, adminUser, adminPass); err != nil {
			log.Fatalf("Fatal: failed to bootstrap administrator: %v", err)
		}
	}

	storeDB.SetNowFunc(func() time.Time { return time.Now().UTC() })
	hub := ws.NewHub(storeDB)
	kioskSecretBytes, err := resolveKioskSecret(os.Getenv("XEROXGO_KIOSK_SECRET"), devMode)
	if err != nil {
		log.Fatalf("Fatal: %v", err)
	}
	if len(kioskSecretBytes) > 0 {
		hub.SetKioskSecret(kioskSecretBytes)
	}

	proxySecret, err := resolveProxySecret(os.Getenv("XEROXGO_PROXY_SECRET"), devMode)
	if err != nil {
		log.Fatalf("Fatal: %v", err)
	}

	publicURL, err := resolvePublicURL(os.Getenv("XEROXGO_PUBLIC_URL"), devMode)
	if err != nil {
		log.Fatalf("Fatal: %v", err)
	}

	storageCfg, assetsCfg, err := objectstore.ResolveDualBucketConfigsFromEnv(devMode)
	if err != nil {
		log.Fatalf("Fatal: %v", err)
	}
	var objStore objectstore.Store
	var assetsStore objectstore.Store
	if storageCfg.StorageURL != "" {
		objStore, err = objectstore.NewSupabaseStore(storageCfg, nil)
		if err != nil {
			log.Fatalf("Fatal: failed to initialize Supabase documents object store: %v", err)
		}
		assetsStore, err = objectstore.NewSupabaseStore(assetsCfg, nil)
		if err != nil {
			log.Fatalf("Fatal: failed to initialize Supabase assets object store: %v", err)
		}
	} else {
		objStore, err = objectstore.NewLocalStore(filepath.Join(filepath.Dir(jobsDir), "dev_objectstore"))
		if err != nil {
			log.Fatalf("Fatal: failed to initialize local development object store: %v", err)
		}
		assetsStore, err = objectstore.NewLocalStore(filepath.Join(filepath.Dir(jobsDir), "dev_assets_objectstore"))
		if err != nil {
			log.Fatalf("Fatal: failed to initialize local development assets store: %v", err)
		}
	}

	cfg := &serverConfig{
		addr:                      addr,
		dbPath:                    dbPath,
		jobsDir:                   jobsDir,
		devMode:                   devMode,
		kioskSecret:               kioskSecretBytes,
		proxySecret:               proxySecret,
		publicURL:                 publicURL,
		independentUploadsEnabled: strings.EqualFold(strings.TrimSpace(os.Getenv("XEROXGO_INDEPENDENT_UPLOADS_ENABLED")), "true") || strings.TrimSpace(os.Getenv("XEROXGO_INDEPENDENT_UPLOADS_ENABLED")) == "1",
	}

	pinLimiter := NewPINRateLimiter(storeDB, 5, 2*time.Minute, 2*time.Minute)
	app := &appServer{
		cfg:          cfg,
		db:           storeDB,
		hub:          hub,
		objStore:     objStore,
		assetsStore:  assetsStore,
		convWake:     make(chan struct{}, 1),
		pinLimiter:   pinLimiter,
		loginLimiter: newLoginRateLimiter(),
	}
	hub.SetProductPolicy(app.policy())

	mux := app.routes()

	handler := createIngressHandler(mux, proxySecret, devMode)

	srv := &http.Server{
		Addr:    addr,
		Handler: handler,
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go app.startConversionWorker(sigCtx)
	go app.startRetentionCleanupWorker(sigCtx)

	serverErrCh := make(chan error, 1)
	go func() {
		log.Printf("XeroxGo cloud backend listening on %s (dev_mode=%v)", addr, devMode)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrCh <- err
		}
	}()

	select {
	case err := <-serverErrCh:
		log.Fatalf("server failure: %v", err)
	case <-sigCtx.Done():
		log.Printf("shutting down cloud backend...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("graceful shutdown error: %v", err)
		}
	}
}

// routes registers and returns the standard HTTP request multiplexer for the cloud backend.
func (app *appServer) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", app.handleHealthz)
	mux.HandleFunc("/api/conversions", app.handleCreateConversion)
	mux.HandleFunc("/api/conversions/", app.handleConversionRoutes)
	if app.cfg != nil && app.cfg.independentUploadsEnabled {
		mux.HandleFunc(directUploadPath, app.handleDirectDocumentUpload)
		mux.HandleFunc("/api/drafts", app.handleDraftRoot)
		mux.HandleFunc("/api/drafts/", app.handleDraftRoutes)
	}
	mux.HandleFunc("/api/k/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/k/"), "/")
		if len(parts) < 2 || !isValidRouteSegment(parts[0]) {
			http.NotFound(w, r)
			return
		}
		switch len(parts) {
		case 2:
			switch parts[1] {
			case "refill":
				app.handleKioskRefill(w, r)
			case "availability":
				app.handleKioskAvailability(w, r)
			default:
				http.NotFound(w, r)
			}
		case 3:
			switch {
			case (parts[1] == "orders" || parts[1] == "pin") && parts[2] == "lookup":
				app.handlePINLookup(w, r)
			case parts[1] == "sessions" && isValidRouteSegment(parts[2]):
				app.handleGetSession(w, r)
			default:
				http.NotFound(w, r)
			}
		case 4:
			switch {
			case parts[1] == "orders" && isValidRouteSegment(parts[2]):
				switch parts[3] {
				case "claim", "confirm":
					app.handleOrderClaim(w, r)
				case "release":
					app.handleOrderRelease(w, r)
				case "recovery-pin":
					app.handleRecoveryPIN(w, r)
				default:
					http.NotFound(w, r)
				}
			case parts[1] == "sessions" && isValidRouteSegment(parts[2]):
				switch parts[3] {
				case "initiate-payment":
					app.handleInitiatePayment(w, r)
				case "cancel", "cancel-session":
					app.handleSessionCancel(w, r)
				default:
					http.NotFound(w, r)
				}
			default:
				http.NotFound(w, r)
			}
		case 6:
			if parts[1] == "orders" && isValidRouteSegment(parts[2]) && parts[3] == "jobs" && isValidRouteSegment(parts[4]) && parts[5] == "pdf" {
				app.handleKioskDownloadPDF(w, r, parts[0], parts[2], parts[4])
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/api/orders/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/orders/"), "/")
		switch {
		case len(parts) == 2 && isValidRouteSegment(parts[0]):
			switch parts[1] {
			case "status":
				app.handleOrderStatus(w, r)
			case "recovery-pin":
				app.handleRecoveryPIN(w, r)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	})
	if app.hub != nil {
		mux.HandleFunc("/ws", app.hub.ServeHTTP)
	}
	mux.HandleFunc("/pay/", app.handleDemoPayRoutes)

	// Public Ads API
	mux.HandleFunc("/api/ads", app.handlePublicAds)
	mux.HandleFunc("/api/ads/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/ads/images/") {
			app.handleServeAdImage(w, r)
			return
		}
		app.handlePublicAds(w, r)
	})

	// Public Pricing API
	mux.HandleFunc("/api/pricing", app.handlePublicPricing)

	// Unified Staff Authentication API
	mux.HandleFunc("/api/staff/login", app.handleStaffLogin)
	mux.HandleFunc("/api/staff/logout", app.handleStaffLogout)
	mux.HandleFunc("/api/staff/me", app.handleStaffMe)
	mux.HandleFunc("/api/staff/password", app.handleStaffPassword)

	// Protected Attendant Portal API (requires ADMIN or assigned ATTENDANT role)
	mux.HandleFunc("/api/attendant/kiosks", app.handleAttendantKiosks)
	mux.HandleFunc("/api/attendant/kiosks/", app.handleAttendantKiosks)

	// Protected Admin Dashboard API (requires ADMIN role)
	mux.HandleFunc("/api/admin/staff", app.handleAdminStaff)
	mux.HandleFunc("/api/admin/staff/", app.handleAdminStaff)
	mux.HandleFunc("/api/admin/kiosks", app.handleAdminKiosks)
	mux.HandleFunc("/api/admin/kiosks/", app.handleAdminKiosks)
	mux.HandleFunc("/api/admin/upload-image", app.handleAdminUploadImage)
	mux.HandleFunc("/api/admin/ads", app.handleAdminAds)
	mux.HandleFunc("/api/admin/ads/", app.handleAdminAds)
	mux.HandleFunc("/api/admin/pricing", app.handleAdminPricing)
	mux.HandleFunc("/api/admin/portal-testing", app.handleAdminPortalTesting)
	mux.HandleFunc("/api/admin/analytics", app.handleAdminAnalytics)
	mux.HandleFunc("/api/admin/orders", app.handleAdminOrders)
	mux.HandleFunc("/api/admin/orders/export", app.handleAdminOrdersExport)

	return mux
}

// isValidRouteSegment ensures a single URL path segment is non-empty and free of traversal tokens.
func isValidRouteSegment(seg string) bool {
	return seg != "" && seg != "." && seg != ".." && !strings.ContainsAny(seg, "/\\")
}

// isDirectIngressExemptPath validates exact route shapes for endpoints reachable without Vercel's proxy secret.
func isDirectIngressExemptPath(method, path string) bool {
	if path == directUploadPath {
		return method == http.MethodPost || method == http.MethodOptions
	}
	if path == "/healthz" || path == "/ws" {
		return true
	}
	if method == http.MethodGet || method == http.MethodHead {
		if path == "/api/ads" {
			return true
		}
		if strings.HasPrefix(path, "/api/ads/images/") && objectstore.IsValidAdImageFilename(strings.TrimPrefix(path, "/api/ads/images/")) {
			return true
		}
	}
	if strings.HasPrefix(path, "/api/k/") {
		parts := strings.Split(strings.TrimPrefix(path, "/api/k/"), "/")
		if len(parts) < 3 || !isValidRouteSegment(parts[0]) {
			return false
		}
		switch len(parts) {
		case 3:
			return ((parts[1] == "orders" || parts[1] == "pin") && parts[2] == "lookup") ||
				(parts[1] == "sessions" && isValidRouteSegment(parts[2]))
		case 4:
			if parts[1] == "orders" && isValidRouteSegment(parts[2]) {
				return parts[3] == "claim" || parts[3] == "confirm" || parts[3] == "release"
			}
			if parts[1] == "sessions" && isValidRouteSegment(parts[2]) {
				return parts[3] == "initiate-payment" || parts[3] == "cancel" || parts[3] == "cancel-session"
			}
			return false
		case 6:
			return parts[1] == "orders" && isValidRouteSegment(parts[2]) && parts[3] == "jobs" && isValidRouteSegment(parts[4]) && parts[5] == "pdf"
		default:
			return false
		}
	}
	return false
}

// createIngressHandler wraps the root HTTP mux with CORS headers and proxy secret validation.
func createIngressHandler(mux http.Handler, proxySecret string, devMode bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Ingress proxy secret verification for frontend-facing API routes:
		// When !devMode, requests to frontend-facing routes must carry X-XeroxGo-Proxy-Secret
		// injected by Vercel Edge. Excluded routes are exact-shape direct Pi/health/signed-PDF paths.
		if !devMode {
			path := r.URL.Path
			isExempt := isDirectIngressExemptPath(r.Method, path)

			if !isExempt && (strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/pay/")) {
				reqSecret := strings.TrimSpace(r.Header.Get("X-XeroxGo-Proxy-Secret"))
				if proxySecret == "" || !hmac.Equal([]byte(reqSecret), []byte(proxySecret)) {
					http.NotFound(w, r)
					return
				}
			}
		}

		if r.URL.Path == directUploadPath {
			origin := r.Header.Get("Origin")
			w.Header().Set("Vary", "Origin")
			if origin != "" && !isAllowedDocumentUploadOrigin(origin, devMode) {
				http.Error(w, "Forbidden origin", http.StatusForbidden)
				return
			}
			if origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
				w.Header().Set("Access-Control-Expose-Headers", "Retry-After")
			}
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			mux.ServeHTTP(w, r)
			return
		}

		origin := r.Header.Get("Origin")
		if origin != "" && isAllowedOrigin(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Requested-With, X-XeroxGo-Proxy-Secret")
			w.Header().Set("Access-Control-Expose-Headers", "Content-Length, X-Billed-Sides, X-Total-Sheets, X-Copies, X-Total-Price-Paise, X-Normalized-Pages, X-Padded-Pages, X-SHA256-Checksum")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Vary", "Origin")
		}
		if r.Method == http.MethodOptions {
			if origin != "" && !isAllowedOrigin(origin) {
				http.Error(w, "Forbidden origin", http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// isAllowedOrigin checks if an incoming Origin header is permitted for CORS requests.
func isAllowedOrigin(origin string) bool {
	if origin == "" {
		return false
	}

	// Canonical production and staging domains
	if origin == "https://xeroxgo.vercel.app" || origin == "https://campusprint.vercel.app" {
		return true
	}

	// Local development origins
	if origin == "http://localhost:3000" || origin == "http://localhost:8080" || origin == "http://localhost:5173" ||
		origin == "http://127.0.0.1:3000" || origin == "http://127.0.0.1:8080" || origin == "http://127.0.0.1:5173" {
		return true
	}

	// Preview deployments on Vercel
	if strings.HasPrefix(origin, "https://campusprint-") && strings.HasSuffix(origin, ".vercel.app") {
		return true
	}
	if strings.HasPrefix(origin, "https://xeroxgo-") && strings.HasSuffix(origin, ".vercel.app") {
		return true
	}

	// Custom allowed origins configured via environment variable
	if custom := os.Getenv("XEROXGO_ALLOWED_ORIGINS"); custom != "" {
		for _, o := range strings.Split(custom, ",") {
			if strings.TrimSpace(o) == origin {
				return true
			}
		}
	}

	return false
}

func isAllowedDocumentUploadOrigin(origin string, devMode bool) bool {
	if origin == "https://xeroxgo.vercel.app" || origin == "https://campusprint.vercel.app" {
		return true
	}
	for _, allowed := range strings.Split(os.Getenv("XEROXGO_ALLOWED_ORIGINS"), ",") {
		if origin == strings.TrimSpace(allowed) {
			return true
		}
	}
	return devMode && isAllowedOrigin(origin)
}
