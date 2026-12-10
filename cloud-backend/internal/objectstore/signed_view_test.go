package objectstore

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSupabaseSignsOnlyTheRequestedPDF(t *testing.T) {
	const key = "drafts/example/doc/attempt/source"
	for _, tc := range []struct {
		name, reply string
		valid       bool
	}{
		{"provider relative path", "/object/sign/documents/" + key + "?token=fixture", true},
		{"wrong key", "/object/sign/documents/drafts/example/other/attempt/source?token=fixture", false},
		{"external origin", "https://other.example/storage/v1/object/sign/documents/" + key + "?token=fixture", false},
		{"missing token", "/object/sign/documents/" + key, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					ExpiresIn int `json:"expiresIn"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ExpiresIn != 75 {
					t.Errorf("unexpected TTL %d: %v", body.ExpiresIn, err)
				}
				if r.Method != http.MethodPost || r.Header.Get("apikey") != "local-key" || r.URL.Path != "/storage/v1/object/sign/documents/"+key {
					t.Error("wrong signing request")
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"signedURL": tc.reply})
			}))
			defer provider.Close()
			storage, err := NewSupabaseStore(Config{StorageURL: provider.URL, SecretKey: "local-key", Bucket: "documents"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			link, err := storage.SignPDFView(context.Background(), key, 75*time.Second)
			if tc.valid {
				if err != nil || !strings.HasPrefix(link, provider.URL+"/storage/v1/object/sign/documents/"+key) {
					t.Fatalf("valid provider response was rejected: %v", err)
				}
			} else if err == nil || link != "" {
				t.Fatal("accepted an invalid viewing grant")
			}
		})
	}
}
