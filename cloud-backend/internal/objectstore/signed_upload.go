package objectstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// SignedUploadGrant holds the browser-safe upload target and short-lived upload token
// returned by Supabase Storage's signed upload endpoint.
type SignedUploadGrant struct {
	Bucket   string
	Endpoint string
	Token    string
}

// SignedUploadSigner is implemented by storage adapters that issue object-scoped
// signed upload tokens for direct browser resumable uploads.
type SignedUploadSigner interface {
	CreateSignedUploadToken(ctx context.Context, key string) (SignedUploadGrant, error)
}

// DirectResumableEndpoint returns Supabase's documented direct storage hostname signed TUS endpoint.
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

func (s *SupabaseStore) signedUploadURL(key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return fmt.Sprintf("%s/storage/v1/object/upload/sign/%s/%s", s.baseURL, url.PathEscape(s.bucket), strings.Join(parts, "/"))
}

type signedUploadResponse struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

// CreateSignedUploadToken generates a Supabase signed upload token scoped strictly to key.
func (s *SupabaseStore) CreateSignedUploadToken(ctx context.Context, key string) (SignedUploadGrant, error) {
	if err := ValidateKey(key); err != nil {
		return SignedUploadGrant{}, err
	}
	endpoint, err := s.DirectResumableEndpoint()
	if err != nil {
		return SignedUploadGrant{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.signedUploadURL(key), strings.NewReader("{}"))
	if err != nil {
		return SignedUploadGrant{}, fmt.Errorf("build signed upload request: %w", err)
	}
	s.applyAuth(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return SignedUploadGrant{}, fmt.Errorf("signed upload request failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return SignedUploadGrant{}, fmt.Errorf("signed upload rejected unexpected redirect status %d", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SignedUploadGrant{}, fmt.Errorf("signed upload returned status %d", resp.StatusCode)
	}

	var parsed signedUploadResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return SignedUploadGrant{}, fmt.Errorf("decode signed upload response: %w", err)
	}
	token := strings.TrimSpace(parsed.Token)
	if token == "" && parsed.URL != "" {
		if u, uErr := url.Parse(parsed.URL); uErr == nil {
			token = strings.TrimSpace(u.Query().Get("token"))
		}
	}
	if token == "" {
		return SignedUploadGrant{}, errors.New("signed upload response missing token")
	}
	return SignedUploadGrant{
		Bucket:   s.bucket,
		Endpoint: endpoint,
		Token:    token,
	}, nil
}
