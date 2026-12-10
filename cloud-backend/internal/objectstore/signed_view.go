package objectstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// PDFViewerSigner grants a temporary read-only URL for one private PDF.
type PDFViewerSigner interface {
	SignPDFView(context.Context, string, time.Duration) (string, error)
}

func (s *SupabaseStore) SignPDFView(ctx context.Context, key string, ttl time.Duration) (string, error) {
	seconds := int(ttl / time.Second)
	if !IsDocumentKey(key) || seconds <= 0 || seconds > 900 {
		return "", errors.New("invalid PDF viewing grant")
	}
	target := strings.Replace(s.objectURL(key), "/storage/v1/object/", "/storage/v1/object/sign/", 1)
	body, _ := json.Marshal(map[string]int{"expiresIn": seconds})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	s.applyAuth(req)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", errors.New("storage signing request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errors.New("storage signing rejected")
	}
	var grant struct {
		SignedURL string `json:"signedURL"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&grant)
	relative, parseErr := url.Parse(grant.SignedURL)
	origin, originErr := url.Parse(s.baseURL)
	expected, expectedErr := url.Parse(target)
	if err != nil || parseErr != nil || originErr != nil || expectedErr != nil || relative.IsAbs() ||
		relative.Host != "" || relative.User != nil || relative.Fragment != "" || relative.Query().Get("token") == "" {
		return "", errors.New("invalid storage signing response")
	}
	if relative.Path == strings.TrimPrefix(expected.Path, "/storage/v1") {
		relative.Path = "/storage/v1" + relative.Path
		relative.RawPath = ""
	}
	if relative.Path != expected.Path {
		return "", errors.New("storage grant does not match PDF")
	}
	return origin.ResolveReference(relative).String(), nil
}
