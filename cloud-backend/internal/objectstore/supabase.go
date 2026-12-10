package objectstore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const defaultHTTPTimeout = 90 * time.Second

// SupabaseStore implements Store against Supabase Storage's native REST API.
type SupabaseStore struct {
	baseURL   string
	secretKey string
	bucket    string
	client    *http.Client
}

// NewSupabaseStore constructs a Supabase Storage REST adapter with redirect credential forwarding disabled.
func NewSupabaseStore(cfg Config, httpClient *http.Client) (*SupabaseStore, error) {
	if strings.TrimSpace(cfg.StorageURL) == "" || strings.TrimSpace(cfg.SecretKey) == "" {
		return nil, ErrConfigMissing
	}
	bucket := strings.TrimSpace(cfg.Bucket)
	if bucket == "" {
		bucket = DefaultDocumentsBucket
	}

	client := &http.Client{
		Timeout: defaultHTTPTimeout,
	}
	if httpClient != nil {
		// Copy client config while enforcing no automatic redirect following so credentials are never forwarded.
		copied := *httpClient
		if copied.Timeout == 0 {
			copied.Timeout = defaultHTTPTimeout
		}
		client = &copied
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	return &SupabaseStore{
		baseURL:   strings.TrimRight(cfg.StorageURL, "/"),
		secretKey: cfg.SecretKey,
		bucket:    bucket,
		client:    client,
	}, nil
}

func (s *SupabaseStore) objectURL(key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return fmt.Sprintf("%s/storage/v1/object/%s/%s", s.baseURL, url.PathEscape(s.bucket), strings.Join(parts, "/"))
}

func (s *SupabaseStore) applyAuth(req *http.Request) {
	req.Header.Set("apikey", s.secretKey)
}

func (s *SupabaseStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	if size <= 0 {
		return fmt.Errorf("invalid object size %d", size)
	}
	if size > MaxObjectSizeBytes {
		return ErrTooLarge
	}
	if strings.TrimSpace(contentType) == "" {
		contentType = "application/octet-stream"
	}

	// Bound the reader strictly to size+1 to detect unexpected extra bytes without buffering in memory.
	lr := io.LimitReader(r, size+1)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.objectURL(key), lr)
	if err != nil {
		return fmt.Errorf("build upload request: %w", err)
	}
	s.applyAuth(req)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("x-upsert", "false")
	req.ContentLength = size

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("storage upload failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return fmt.Errorf("storage upload rejected unexpected redirect status %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusConflict {
		return ErrAlreadyExists
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("storage upload returned status %d", resp.StatusCode)
	}
	return nil
}

func (s *SupabaseStore) Get(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	if err := ValidateKey(key); err != nil {
		return nil, ObjectInfo{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.objectURL(key), nil)
	if err != nil {
		return nil, ObjectInfo{}, fmt.Errorf("build get request: %w", err)
	}
	s.applyAuth(req)

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, ObjectInfo{}, fmt.Errorf("storage get failed: %w", err)
	}

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		return nil, ObjectInfo{}, fmt.Errorf("storage get rejected unexpected redirect status %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, ObjectInfo{}, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, ObjectInfo{}, fmt.Errorf("storage get returned status %d", resp.StatusCode)
	}

	size := resp.ContentLength
	if size < 0 {
		if cl := strings.TrimSpace(resp.Header.Get("Content-Length")); cl != "" {
			if parsed, err := strconv.ParseInt(cl, 10, 64); err == nil {
				size = parsed
			}
		}
	}
	if size > MaxObjectSizeBytes {
		resp.Body.Close()
		return nil, ObjectInfo{}, ErrTooLarge
	}

	info := ObjectInfo{
		Key:         key,
		SizeBytes:   size,
		ContentType: resp.Header.Get("Content-Type"),
	}
	return resp.Body, info, nil
}

func (s *SupabaseStore) Head(ctx context.Context, key string) (ObjectInfo, error) {
	if err := ValidateKey(key); err != nil {
		return ObjectInfo{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodHead, s.objectURL(key), nil)
	if err != nil {
		return ObjectInfo{}, fmt.Errorf("build head request: %w", err)
	}
	s.applyAuth(req)

	resp, err := s.client.Do(req)
	if err != nil {
		return ObjectInfo{}, fmt.Errorf("storage head failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return ObjectInfo{}, fmt.Errorf("storage head rejected unexpected redirect status %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound {
		return ObjectInfo{}, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ObjectInfo{}, fmt.Errorf("storage head returned status %d", resp.StatusCode)
	}

	size := resp.ContentLength
	if size < 0 {
		if cl := strings.TrimSpace(resp.Header.Get("Content-Length")); cl != "" {
			if parsed, err := strconv.ParseInt(cl, 10, 64); err == nil {
				size = parsed
			}
		}
	}
	return ObjectInfo{
		Key:         key,
		SizeBytes:   size,
		ContentType: resp.Header.Get("Content-Type"),
	}, nil
}

func (s *SupabaseStore) Delete(ctx context.Context, key string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.objectURL(key), nil)
	if err != nil {
		return fmt.Errorf("build delete request: %w", err)
	}
	s.applyAuth(req)

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("storage delete failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return fmt.Errorf("storage delete rejected unexpected redirect status %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	// Supabase Storage returns HTTP 400 with {"statusCode":"404","error":"not_found"} when deleting a missing key.
	if resp.StatusCode == http.StatusBadRequest && (strings.Contains(string(body), `"statusCode":"404"`) || strings.Contains(string(body), `"not_found"`)) {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("storage delete returned status %d", resp.StatusCode)
	}
	return nil
}

type supabaseListRequest struct {
	Prefix string `json:"prefix"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
}

type supabaseListEntry struct {
	Name     string `json:"name"`
	ID       string `json:"id"`
	Metadata struct {
		Size     int64  `json:"size"`
		Mimetype string `json:"mimetype"`
	} `json:"metadata"`
}

func (s *SupabaseStore) List(ctx context.Context, prefix string, limit, offset int) ([]ListEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	cleanPrefix := strings.Trim(strings.TrimSpace(prefix), "/")
	listPrefix := cleanPrefix
	if listPrefix != "" {
		listPrefix += "/"
	}
	payload, err := json.Marshal(supabaseListRequest{
		Prefix: listPrefix,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s/storage/v1/object/list/%s", s.baseURL, url.PathEscape(s.bucket))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build list request: %w", err)
	}
	s.applyAuth(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("storage list failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("storage list rejected unexpected redirect status %d", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("storage list returned status %d", resp.StatusCode)
	}

	var entries []supabaseListEntry
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode list response: %w", err)
	}

	out := make([]ListEntry, 0, len(entries))
	for _, e := range entries {
		name := strings.Trim(e.Name, "/")
		if name == "" {
			continue
		}
		fullKey := name
		if cleanPrefix != "" && !strings.HasPrefix(fullKey, cleanPrefix+"/") {
			fullKey = cleanPrefix + "/" + name
		}
		isFolder := e.ID == ""
		out = append(out, ListEntry{
			Key:         fullKey,
			IsFolder:    isFolder,
			SizeBytes:   e.Metadata.Size,
			ContentType: e.Metadata.Mimetype,
		})
	}
	return out, nil
}
