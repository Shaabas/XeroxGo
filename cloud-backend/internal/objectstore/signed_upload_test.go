package objectstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func makeTestJWT(expUnix int64) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS512"}`))
	pl, _ := json.Marshal(map[string]any{"exp": expUnix, "scope": "upload"})
	payload := base64.RawURLEncoding.EncodeToString(pl)
	return hdr + "." + payload + ".sig"
}

func TestDraftSourceObjectKey_And_ValidateKey(t *testing.T) {
	key, err := DraftSourceObjectKey("dft_123", "doc_456", "att_789")
	if err != nil {
		t.Fatalf("DraftSourceObjectKey: %v", err)
	}
	if key != "drafts/dft_123/doc_456/att_789/source" {
		t.Fatalf("unexpected key %q", key)
	}
	if !IsDocumentKey(key) {
		t.Fatalf("expected IsDocumentKey(%q) to be true", key)
	}

	invalid := []string{
		"drafts/dft_123/doc_456/att_789/other",
		"drafts/dft_123/doc_456/source",
		"drafts/dft_123/../doc_456/att_789/source",
	}
	for _, k := range invalid {
		if err := ValidateKey(k); err == nil {
			t.Errorf("expected ValidateKey(%q) error, got nil", k)
		}
	}
}

func TestSupabaseStore_CreateSignedUploadToken(t *testing.T) {
	futureExp := time.Now().UTC().Add(2 * time.Hour).Unix()
	validTok := makeTestJWT(futureExp)
	expiredTok := makeTestJWT(time.Now().UTC().Add(-1 * time.Minute).Unix())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("apikey") != "sb_secret_test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/storage/v1/object/upload/sign/xeroxgo-documents/drafts/d1/doc1/att1/source":
			_, _ = w.Write([]byte(`{"url":"/storage/v1/object/upload/sign/xeroxgo-documents/drafts/d1/doc1/att1/source?token=` + validTok + `","token":"` + validTok + `"}`))
		case "/storage/v1/object/upload/sign/xeroxgo-documents/drafts/d1/doc1/att_exp/source":
			_, _ = w.Write([]byte(`{"token":"` + expiredTok + `"}`))
		case "/storage/v1/object/upload/sign/xeroxgo-documents/drafts/d1/doc1/att_bad/source":
			_, _ = w.Write([]byte(`{"token":"not-a-jwt"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st, err := NewSupabaseStore(Config{
		StorageURL: srv.URL,
		SecretKey:  "sb_secret_test",
		Bucket:     DefaultDocumentsBucket,
	}, nil)
	if err != nil {
		t.Fatalf("NewSupabaseStore: %v", err)
	}

	grant, err := st.CreateSignedUploadToken(context.Background(), "drafts/d1/doc1/att1/source")
	if err != nil {
		t.Fatalf("CreateSignedUploadToken: %v", err)
	}
	if grant.Token != validTok || grant.Bucket != DefaultDocumentsBucket || grant.TokenExpiresAt.Unix() != futureExp {
		t.Fatalf("unexpected grant: %+v", grant)
	}
	if _, err := st.CreateSignedUploadToken(context.Background(), "drafts/d1/doc1/att_exp/source"); err == nil {
		t.Fatal("expected error for already-expired token")
	}
	if _, err := st.CreateSignedUploadToken(context.Background(), "drafts/d1/doc1/att_bad/source"); err == nil {
		t.Fatal("expected error for malformed non-JWT token")
	}
	if _, err := st.CreateSignedUploadToken(context.Background(), "drafts/invalid"); err == nil {
		t.Fatal("expected error for invalid key")
	}
}
