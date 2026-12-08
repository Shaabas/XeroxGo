package objectstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SignedUploadGrant holds the browser-safe upload target, short-lived upload token,
// and validated provider token expiry returned by Supabase Storage's signed upload endpoint.
type SignedUploadGrant struct {
	Bucket         string
	Endpoint       string
	Token          string
	TokenExpiresAt time.Time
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
	tokenExp, err := parseSignedUploadTokenExpiry(token, time.Now().UTC())
	if err != nil {
		return SignedUploadGrant{}, fmt.Errorf("invalid signed upload token expiry: %w", err)
	}
	return SignedUploadGrant{
		Bucket:         s.bucket,
		Endpoint:       endpoint,
		Token:          token,
		TokenExpiresAt: tokenExp,
	}, nil
}

func parseSignedUploadTokenExpiry(token string, now time.Time) (time.Time, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return time.Time{}, errors.New("token is not a compact JWS")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, fmt.Errorf("decode token payload: %w", err)
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return time.Time{}, fmt.Errorf("parse token claims: %w", err)
	}
	if claims.Exp <= 0 {
		return time.Time{}, errors.New("token missing positive exp claim")
	}
	exp := time.Unix(claims.Exp, 0).UTC()
	if !exp.After(now.UTC()) {
		return time.Time{}, errors.New("issued signed upload token is already expired")
	}
	return exp, nil
}
