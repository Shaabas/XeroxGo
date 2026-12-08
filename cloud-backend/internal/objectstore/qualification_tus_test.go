package objectstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestValidateQualificationKey_StrictNamespace(t *testing.T) {
	runID := "run-abc123"
	valid := []string{
		"qualification/r1/run-abc123/draft1/doc.pdf",
		"qualification/r1/run-abc123/file.bin",
	}
	for _, k := range valid {
		if err := ValidateQualificationKey(runID, k); err != nil {
			t.Errorf("ValidateQualificationKey(%q, %q) unexpected error: %v", runID, k, err)
		}
	}

	invalid := []string{
		"",
		"orders/ord_1/job_1.pdf",
		"conversions/conv_1/source",
		"qualification/r1/other-run/doc.pdf",
		"qualification/r1/run-abc123/",
		"qualification/r1/run-abc123/../other/doc.pdf",
		"qualification/r1/run-abc123/doc.pdf?upsert=true",
		"/qualification/r1/run-abc123/doc.pdf",
	}
	for _, k := range invalid {
		if err := ValidateQualificationKey(runID, k); err == nil {
			t.Errorf("ValidateQualificationKey(%q, %q) expected error, got nil", runID, k)
		}
	}
}

func TestDirectResumableEndpoint(t *testing.T) {
	st, err := NewSupabaseStore(Config{
		StorageURL: "https://myprojectref.supabase.co",
		SecretKey:  "sb_secret_test",
		Bucket:     DefaultDocumentsBucket,
	}, nil)
	if err != nil {
		t.Fatalf("NewSupabaseStore: %v", err)
	}
	ep, err := st.DirectResumableEndpoint()
	if err != nil {
		t.Fatalf("DirectResumableEndpoint: %v", err)
	}
	want := "https://myprojectref.storage.supabase.co/storage/v1/upload/resumable/sign"
	if ep != want {
		t.Fatalf("got %q, want %q", ep, want)
	}
}

func TestQualificationSignedUploadAndBoundedVerify(t *testing.T) {
	payload := []byte("hello-qualification-tus-payload")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	runID := "run-1234"
	key := "qualification/r1/run-1234/d1/test.pdf"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("apikey") != "sb_secret_test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/storage/v1/object/upload/sign/xeroxgo-documents/"+key:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"url":"/storage/v1/object/upload/sign/xeroxgo-documents/` + key + `?token=tok_abc","token":"tok_abc"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/storage/v1/object/xeroxgo-documents/"+key:
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(payload)
		case r.Method == http.MethodDelete && r.URL.Path == "/storage/v1/object/xeroxgo-documents/"+key:
			w.WriteHeader(http.StatusOK)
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

	ctx := context.Background()
	tok, err := st.CreateQualificationSignedUploadToken(ctx, runID, key)
	if err != nil {
		t.Fatalf("CreateQualificationSignedUploadToken: %v", err)
	}
	if tok != "tok_abc" {
		t.Fatalf("got token %q, want tok_abc", tok)
	}

	// Cross-namespace signing must fail before hitting HTTP.
	if _, err := st.CreateQualificationSignedUploadToken(ctx, runID, "orders/o1/j1.pdf"); !errors.Is(err, ErrQualificationScope) {
		t.Fatalf("expected ErrQualificationScope, got %v", err)
	}

	gotSize, gotSHA, err := st.VerifyQualificationObject(ctx, runID, key, int64(len(payload)), wantSHA)
	if err != nil {
		t.Fatalf("VerifyQualificationObject: %v", err)
	}
	if gotSize != int64(len(payload)) || !strings.EqualFold(gotSHA, wantSHA) {
		t.Fatalf("unexpected verify output: size=%d sha=%s", gotSize, gotSHA)
	}

	if _, _, err := st.VerifyQualificationObject(ctx, runID, key, int64(len(payload)+1), wantSHA); !errors.Is(err, ErrSizeMismatch) {
		t.Fatalf("expected ErrSizeMismatch, got %v", err)
	}
	if _, _, err := st.VerifyQualificationObject(ctx, runID, key, int64(len(payload)), strings.Repeat("0", 64)); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch, got %v", err)
	}
	if err := st.DeleteQualificationObject(ctx, runID, key); err != nil {
		t.Fatalf("DeleteQualificationObject: %v", err)
	}
}
