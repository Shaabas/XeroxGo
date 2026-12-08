package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"xeroxgo/cloud-backend/internal/objectstore"
)

//go:embed static/index.html
var indexHTML []byte

type manifestEntry struct {
	UploadID       string    `json:"upload_id"`
	DraftID        string    `json:"draft_id"`
	ObjectKey      string    `json:"object_key"`
	ExpectedSize   int64     `json:"expected_size"`
	ExpectedSHA256 string    `json:"expected_sha256,omitempty"`
	ActualSize     int64     `json:"actual_size,omitempty"`
	ActualSHA256   string    `json:"actual_sha256,omitempty"`
	State          string    `json:"state"`
	Revoked        bool      `json:"revoked"`
	Completed      bool      `json:"completed"`
	Completing     bool      `json:"-"`
	CreatedAt      time.Time `json:"created_at"`
}

type qualificationServer struct {
	runID     string
	bucket    string
	endpoint  string
	store     *objectstore.SupabaseStore
	tusJSPath string

	mu       sync.Mutex
	manifest map[string]*manifestEntry
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func sanitizeFilename(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." || name == ".." {
		return "document.pdf"
	}
	var b strings.Builder
	for i := 0; i < len(name) && b.Len() < 64; i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		return "document.pdf"
	}
	return out
}

func sanitizeSegment(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < 48; i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (q *qualificationServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexHTML)
	})
	mux.HandleFunc("GET /tus.min.js", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, q.tusJSPath)
	})
	mux.HandleFunc("GET /qualify/info", q.handleInfo)
	mux.HandleFunc("POST /qualify/sign", q.handleSign)
	mux.HandleFunc("POST /qualify/revoke", q.handleRevoke)
	mux.HandleFunc("POST /qualify/complete", q.handleComplete)
	mux.HandleFunc("POST /qualify/head", q.handleHead)
	mux.HandleFunc("GET /qualify/manifest", q.handleManifest)
	mux.HandleFunc("POST /qualify/cleanup", q.handleCleanup)
	return mux
}

func (q *qualificationServer) handleInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"run_id":                q.runID,
		"bucket":                q.bucket,
		"endpoint":              q.endpoint,
		"max_object_size_bytes": objectstore.MaxObjectSizeBytes,
	})
}

func (q *qualificationServer) handleSign(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DraftID   string `json:"draft_id"`
		Filename  string `json:"filename"`
		SizeBytes int64  `json:"size_bytes"`
		SHA256Hex string `json:"sha256_hex"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	draftID := sanitizeSegment(req.DraftID)
	if draftID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "draft_id is required"})
		return
	}
	if req.SizeBytes <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "size_bytes must be positive"})
		return
	}
	if req.SizeBytes > objectstore.MaxObjectSizeBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
			"error": fmt.Sprintf("size_bytes %d exceeds maximum %d", req.SizeBytes, objectstore.MaxObjectSizeBytes),
		})
		return
	}

	uploadID := "upl-" + randomHex(8)
	safeName := sanitizeFilename(req.Filename)
	objectKey := fmt.Sprintf("%s/%s/%s/%s-%s", objectstore.QualificationPrefixRoot, q.runID, draftID, uploadID, safeName)

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	token, err := q.store.CreateQualificationSignedUploadToken(ctx, q.runID, objectKey)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("sign failed: %v", err)})
		return
	}

	q.mu.Lock()
	q.manifest[uploadID] = &manifestEntry{
		UploadID:       uploadID,
		DraftID:        draftID,
		ObjectKey:      objectKey,
		ExpectedSize:   req.SizeBytes,
		ExpectedSHA256: strings.ToLower(strings.TrimSpace(req.SHA256Hex)),
		State:          "SIGNED",
		CreatedAt:      time.Now().UTC(),
	}
	q.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"upload_id":  uploadID,
		"draft_id":   draftID,
		"object_key": objectKey,
		"bucket":     q.bucket,
		"endpoint":   q.endpoint,
		"token":      token,
	})
}

func (q *qualificationServer) handleRevoke(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UploadID string `json:"upload_id"`
		DraftID  string `json:"draft_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	entry, ok := q.manifest[strings.TrimSpace(req.UploadID)]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "upload_id not found"})
		return
	}
	if req.DraftID != "" && entry.DraftID != sanitizeSegment(req.DraftID) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-draft revoke forbidden"})
		return
	}
	if entry.Completed {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "already completed"})
		return
	}
	entry.Revoked = true
	entry.State = "REVOKED"
	writeJSON(w, http.StatusOK, map[string]any{"status": "revoked", "upload_id": entry.UploadID})
}

func (q *qualificationServer) handleComplete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UploadID       string `json:"upload_id"`
		DraftID        string `json:"draft_id"`
		ExpectedSize   int64  `json:"expected_size"`
		ExpectedSHA256 string `json:"expected_sha256"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}

	uploadID := strings.TrimSpace(req.UploadID)
	draftID := sanitizeSegment(req.DraftID)

	q.mu.Lock()
	entry, ok := q.manifest[uploadID]
	if !ok {
		q.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown upload_id"})
		return
	}
	if entry.DraftID != draftID {
		q.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-draft completion denied"})
		return
	}
	if entry.Revoked {
		q.mu.Unlock()
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "revoked authorization cannot publish"})
		return
	}
	if entry.Completed || entry.Completing {
		q.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "duplicate completion rejected"})
		return
	}
	entry.Completing = true
	objectKey := entry.ObjectKey
	expectedSize := entry.ExpectedSize
	if req.ExpectedSize > 0 {
		expectedSize = req.ExpectedSize
	}
	expectedSHA := entry.ExpectedSHA256
	if strings.TrimSpace(req.ExpectedSHA256) != "" {
		expectedSHA = strings.TrimSpace(req.ExpectedSHA256)
	}
	q.mu.Unlock()

	defer func() {
		q.mu.Lock()
		entry.Completing = false
		q.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()

	actualSize, actualSHA, err := q.store.VerifyQualificationObject(ctx, q.runID, objectKey, expectedSize, expectedSHA)
	if err != nil {
		switch {
		case errors.Is(err, objectstore.ErrNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.Is(err, objectstore.ErrTooLarge):
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
		case errors.Is(err, objectstore.ErrSizeMismatch), errors.Is(err, objectstore.ErrChecksumMismatch):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		}
		return
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if entry.Revoked {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "revoked during verification"})
		return
	}
	if entry.Completed {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "duplicate completion rejected"})
		return
	}
	entry.Completed = true
	entry.State = "COMPLETED"
	entry.ActualSize = actualSize
	entry.ActualSHA256 = actualSHA

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "completed",
		"upload_id":     entry.UploadID,
		"draft_id":      entry.DraftID,
		"object_key":    entry.ObjectKey,
		"actual_size":   actualSize,
		"actual_sha256": actualSHA,
	})
}

func (q *qualificationServer) handleHead(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ObjectKey string `json:"object_key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	info, err := q.store.HeadQualificationObject(ctx, q.runID, req.ObjectKey)
	if err != nil {
		if errors.Is(err, objectstore.ErrNotFound) {
			writeJSON(w, http.StatusOK, map[string]any{"exists": false})
			return
		}
		if errors.Is(err, objectstore.ErrQualificationScope) || errors.Is(err, objectstore.ErrInvalidKey) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"exists":       true,
		"size_bytes":   info.SizeBytes,
		"content_type": info.ContentType,
	})
}

func (q *qualificationServer) handleManifest(w http.ResponseWriter, _ *http.Request) {
	q.mu.Lock()
	entries := make([]manifestEntry, 0, len(q.manifest))
	for _, e := range q.manifest {
		entries = append(entries, *e)
	}
	q.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"run_id":  q.runID,
		"entries": entries,
	})
}

func (q *qualificationServer) listAllQualificationKeys(ctx context.Context) ([]string, error) {
	root := fmt.Sprintf("%s/%s", objectstore.QualificationPrefixRoot, q.runID)
	queue := []string{root}
	var keys []string

	for len(queue) > 0 {
		prefix := queue[0]
		queue = queue[1:]
		offset := 0
		for {
			entries, err := q.store.List(ctx, prefix, 100, offset)
			if err != nil {
				return keys, err
			}
			for _, e := range entries {
				if e.IsFolder {
					queue = append(queue, e.Key)
				} else if err := objectstore.ValidateQualificationKey(q.runID, e.Key); err == nil {
					keys = append(keys, e.Key)
				}
			}
			if len(entries) < 100 {
				break
			}
			offset += len(entries)
		}
	}
	return keys, nil
}

func (q *qualificationServer) handleCleanup(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	keySet := map[string]struct{}{}
	q.mu.Lock()
	for _, e := range q.manifest {
		keySet[e.ObjectKey] = struct{}{}
	}
	q.mu.Unlock()

	listed, err := q.listAllQualificationKeys(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("list failed: %v", err)})
		return
	}
	for _, k := range listed {
		keySet[k] = struct{}{}
	}

	deleted := make([]string, 0, len(keySet))
	for k := range keySet {
		if delErr := q.store.DeleteQualificationObject(ctx, q.runID, k); delErr != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("delete %s failed: %v", k, delErr)})
			return
		}
		deleted = append(deleted, k)
	}

	remaining, err := q.listAllQualificationKeys(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("verify list failed: %v", err)})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"run_id":          q.runID,
		"deleted_keys":    deleted,
		"remaining_count": len(remaining),
		"remaining_keys":  remaining,
	})
}

func resolveTusJSPath() string {
	candidates := []string{
		os.Getenv("QUALIFY_TUS_JS_PATH"),
		filepath.Join("frontend", "node_modules", "tus-js-client", "dist", "tus.min.js"),
		filepath.Join("..", "..", "frontend", "node_modules", "tus-js-client", "dist", "tus.min.js"),
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return candidates[1]
}

func main() {
	cfg, err := objectstore.ResolveConfigFromEnv(false)
	if err != nil {
		log.Fatalf("storage config error: %v", err)
	}
	st, err := objectstore.NewSupabaseStore(cfg, nil)
	if err != nil {
		log.Fatalf("init supabase store: %v", err)
	}
	endpoint, err := st.DirectResumableEndpoint()
	if err != nil {
		log.Fatalf("resolve resumable endpoint: %v", err)
	}

	runID := strings.TrimSpace(os.Getenv("QUALIFY_RUN_ID"))
	if runID == "" {
		runID = "run-" + randomHex(6)
	}
	if err := objectstore.ValidateQualificationRunID(runID); err != nil {
		log.Fatalf("invalid QUALIFY_RUN_ID: %v", err)
	}

	addr := strings.TrimSpace(os.Getenv("QUALIFY_ADDR"))
	if addr == "" {
		addr = "127.0.0.1:8787"
	}

	srv := &qualificationServer{
		runID:     runID,
		bucket:    cfg.Bucket,
		endpoint:  endpoint,
		store:     st,
		tusJSPath: resolveTusJSPath(),
		manifest:  make(map[string]*manifestEntry),
	}

	log.Printf("[QUALIFY] listening on http://%s (run_id=%s bucket=%s)", addr, runID, cfg.Bucket)
	if err := http.ListenAndServe(addr, srv.routes()); err != nil {
		log.Fatalf("server error: %v", err)
	}
}
