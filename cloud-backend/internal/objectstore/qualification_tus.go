package objectstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const QualificationPrefixRoot = "qualification/r1"

var (
	ErrQualificationScope = errors.New("object key outside qualification run namespace")
	ErrSizeMismatch       = errors.New("actual object size does not match expected size")
	ErrChecksumMismatch   = errors.New("actual object sha256 does not match expected checksum")
)

// ValidateQualificationRunID checks that runID is a safe, non-empty identifier segment.
func ValidateQualificationRunID(runID string) error {
	if runID == "" || len(runID) > 64 {
		return ErrQualificationScope
	}
	for i := 0; i < len(runID); i++ {
		c := runID[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' && c != '_' {
			return ErrQualificationScope
		}
	}
	return nil
}

// ValidateQualificationKey enforces strict isolation to qualification/r1/<runID>/...
func ValidateQualificationKey(runID, key string) error {
	if err := ValidateQualificationRunID(runID); err != nil {
		return err
	}
	if key == "" || strings.HasPrefix(key, "/") || strings.HasSuffix(key, "/") {
		return ErrInvalidKey
	}
	if strings.ContainsAny(key, "\\?#\x00\r\n") {
		return ErrInvalidKey
	}
	parts := strings.Split(key, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return ErrInvalidKey
		}
	}
	expectedPrefix := QualificationPrefixRoot + "/" + runID + "/"
	if !strings.HasPrefix(key, expectedPrefix) || len(key) <= len(expectedPrefix) {
		return ErrQualificationScope
	}
	return nil
}

// DirectResumableEndpoint returns Supabase's documented direct storage hostname signed TUS endpoint.
// For a project URL like https://<ref>.supabase.co, it returns
// https://<ref>.storage.supabase.co/storage/v1/upload/resumable/sign.
func (s *SupabaseStore) DirectResumableEndpoint() (string, error) {
	u, err := url.Parse(s.baseURL)
	if err != nil {
		return "", fmt.Errorf("parse storage base URL: %w", err)
	}
	host := u.Hostname()
	port := u.Port()
	if strings.HasSuffix(host, ".supabase.co") && !strings.HasSuffix(host, ".storage.supabase.co") {
		ref := strings.TrimSuffix(host, ".supabase.co")
		if ref != "" && !strings.Contains(ref, ".") {
			host = ref + ".storage.supabase.co"
		}
	}
	if port != "" {
		u.Host = host + ":" + port
	} else {
		u.Host = host
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/storage/v1/upload/resumable/sign"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

type signedUploadResponse struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

func (s *SupabaseStore) signedUploadURL(key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return fmt.Sprintf("%s/storage/v1/object/upload/sign/%s/%s", s.baseURL, url.PathEscape(s.bucket), strings.Join(parts, "/"))
}

// CreateQualificationSignedUploadToken generates a Supabase signed upload token scoped to key
// inside qualification/r1/<runID>/.
func (s *SupabaseStore) CreateQualificationSignedUploadToken(ctx context.Context, runID, key string) (string, error) {
	if err := ValidateQualificationKey(runID, key); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.signedUploadURL(key), strings.NewReader("{}"))
	if err != nil {
		return "", fmt.Errorf("build signed upload request: %w", err)
	}
	s.applyAuth(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("signed upload request failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return "", fmt.Errorf("signed upload rejected unexpected redirect status %d", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("signed upload returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed signedUploadResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode signed upload response: %w", err)
	}
	token := strings.TrimSpace(parsed.Token)
	if token == "" && parsed.URL != "" {
		if u, uErr := url.Parse(parsed.URL); uErr == nil {
			token = strings.TrimSpace(u.Query().Get("token"))
		}
	}
	if token == "" {
		return "", errors.New("signed upload response missing token")
	}
	return token, nil
}

// HeadQualificationObject retrieves metadata for an object strictly within qualification/r1/<runID>/.
func (s *SupabaseStore) HeadQualificationObject(ctx context.Context, runID, key string) (ObjectInfo, error) {
	if err := ValidateQualificationKey(runID, key); err != nil {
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

// GetQualificationObject opens a bounded stream for an object strictly within qualification/r1/<runID>/.
func (s *SupabaseStore) GetQualificationObject(ctx context.Context, runID, key string) (io.ReadCloser, ObjectInfo, error) {
	if err := ValidateQualificationKey(runID, key); err != nil {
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

	return resp.Body, ObjectInfo{
		Key:         key,
		SizeBytes:   size,
		ContentType: resp.Header.Get("Content-Type"),
	}, nil
}

// DeleteQualificationObject deletes an object strictly within qualification/r1/<runID>/.
func (s *SupabaseStore) DeleteQualificationObject(ctx context.Context, runID, key string) error {
	if err := ValidateQualificationKey(runID, key); err != nil {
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

// VerifyQualificationObject streams an uploaded object through a bounded reader (MaxObjectSizeBytes+1),
// validates actual size and SHA-256 checksum, and returns the verified size and lowercase hex SHA-256.
func (s *SupabaseStore) VerifyQualificationObject(ctx context.Context, runID, key string, expectedSize int64, expectedSHA256 string) (int64, string, error) {
	rc, _, err := s.GetQualificationObject(ctx, runID, key)
	if err != nil {
		return 0, "", err
	}
	defer rc.Close()

	h := sha256.New()
	actualSize, err := io.Copy(h, io.LimitReader(rc, MaxObjectSizeBytes+1))
	if err != nil {
		return 0, "", fmt.Errorf("stream object: %w", err)
	}
	if actualSize > MaxObjectSizeBytes {
		return 0, "", ErrTooLarge
	}
	if expectedSize > 0 && actualSize != expectedSize {
		return actualSize, "", fmt.Errorf("%w: got %d, expected %d", ErrSizeMismatch, actualSize, expectedSize)
	}
	actualSHA := hex.EncodeToString(h.Sum(nil))
	if trimmed := strings.TrimSpace(expectedSHA256); trimmed != "" && !strings.EqualFold(actualSHA, trimmed) {
		return actualSize, actualSHA, fmt.Errorf("%w: got %s, expected %s", ErrChecksumMismatch, actualSHA, strings.ToLower(trimmed))
	}
	return actualSize, actualSHA, nil
}
