package objectstore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("apikey") != "sb_secret_test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/storage/v1/object/upload/sign/xeroxgo-documents/drafts/d1/doc1/att1/source" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"url":"/storage/v1/object/upload/sign/xeroxgo-documents/drafts/d1/doc1/att1/source?token=tok_signed_1","token":"tok_signed_1"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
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
	if grant.Token != "tok_signed_1" || grant.Bucket != DefaultDocumentsBucket {
		t.Fatalf("unexpected grant: %+v", grant)
	}
	if _, err := st.CreateSignedUploadToken(context.Background(), "drafts/invalid"); err == nil {
		t.Fatal("expected error for invalid key")
	}
}
