package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const testRunID = "00112233445566778899aabb"
const testTUS = "/storage/v1/upload/resumable/sign"

func fakeGrant(t *testing.T, name string, exp time.Time) string {
	t.Helper()
	claims, err := json.Marshal(map[string]any{"iat": exp.Add(-2 * time.Hour).Unix(), "exp": exp.Unix(), "upsert": false, "scope": "upload", "url": bucket + "/qualification/r1/" + testRunID + "/" + name})
	if err != nil {
		t.Fatal(err)
	}
	return "header." + base64.RawURLEncoding.EncodeToString(claims) + ".secret-signature"
}

func TestRaceFinalizesExactDistinctResourcesConcurrently(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var lock sync.Mutex
	var prefixes [][]byte
	var stored []byte
	var deleted bool
	entered := make(chan struct{})
	patches := 0
	token := fakeGrant(t, "race.pdf", time.Now().Add(time.Hour))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		const key = "qualification/r1/" + testRunID + "/race.pdf"
		objectPath := "/storage/v1/object/" + bucket + "/" + key
		data, _ := io.ReadAll(req.Body)
		lock.Lock()
		defer lock.Unlock()
		switch {
		case req.URL.Path == "/storage/v1/object/upload/sign/"+bucket+"/"+key && req.Method == http.MethodPost:
			if req.Header.Get("Apikey") != "private-key" {
				t.Error("signing credential missing")
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"token": token})
		case req.URL.Path == testTUS && req.Method == http.MethodPost:
			if req.Header.Get("X-Signature") != token || req.Header.Get("Apikey") != "" {
				t.Error("incorrect TUS auth")
			}
			if len(prefixes) == 2 {
				if patches != 2 || req.Header.Get("X-Upsert") != "true" {
					t.Error("unexpected third creation")
				}
				http.Error(w, "conflict", 409)
				return
			}
			suffix := []string{"first", "second"}[len(prefixes)]
			prefixes = append(prefixes, data)
			w.Header().Set("Location", testTUS+"/"+suffix)
			w.Header().Set("Upload-Offset", "16")
			w.WriteHeader(201)
		case strings.HasPrefix(req.URL.Path, testTUS+"/"):
			n := 0
			if req.URL.Path == testTUS+"/second" {
				n = 1
			} else if req.URL.Path != testTUS+"/first" {
				t.Error("unexpected resource")
			}
			if len(prefixes) != 2 {
				t.Error("both resources must be created before finalization")
			}
			if req.Method == http.MethodHead {
				w.Header().Set("Upload-Offset", "16")
				return
			}
			if req.Method != http.MethodPatch || req.Header.Get("Upload-Offset") != "16" {
				t.Error("incorrect final PATCH")
			}
			patches++
			if patches == 2 {
				close(entered)
			}
			lock.Unlock()
			select {
			case <-entered:
			case <-ctx.Done():
			}
			lock.Lock()
			if stored != nil {
				w.WriteHeader(409)
				return
			}
			stored = append(bytes.Clone(prefixes[n]), data...)
			w.Header().Set("Upload-Offset", "341")
			w.WriteHeader(204)
		case req.URL.Path == objectPath && req.Method == http.MethodGet:
			if stored == nil {
				w.WriteHeader(404)
				return
			}
			_, _ = w.Write(stored)
		case req.URL.Path == objectPath && req.Method == http.MethodDelete:
			if req.Header.Get("Content-Type") != "" || len(data) != 0 {
				t.Error("cleanup must not declare an empty JSON body")
			}
			deleted = true
			stored = nil
			w.WriteHeader(200)
		default:
			t.Error("request outside test workflow")
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	tus, err := url.Parse(server.URL + testTUS)
	if err != nil {
		t.Fatal(err)
	}
	var evidence bytes.Buffer
	r := run{id: testRunID, secret: "private-key", origin: server.URL, tus: tus, client: server.Client(), out: &evidence}
	if err = r.race(ctx); err != nil {
		t.Fatal(err)
	}
	lock.Lock()
	defer lock.Unlock()
	if !deleted || patches != 2 {
		t.Fatal("race and cleanup were not exercised")
	}
	for _, value := range []string{"private-key", token, testTUS + "/first", testTUS + "/second"} {
		if strings.Contains(evidence.String(), value) {
			t.Fatal("sensitive value in evidence")
		}
	}
}

func TestExpiryChecksRejectEarlyAndOutOfScopeState(t *testing.T) {
	expiry := time.Now().Add(time.Hour).Truncate(time.Second)
	token := fakeGrant(t, "expiry.pdf", expiry)
	tus, _ := url.Parse("https://example.invalid" + testTUS)
	r := run{id: testRunID, tus: tus}
	state := expiryState{Run: testRunID, Token: token, Expires: expiry, Offset: 32, Resource: tus.String() + "/test"}
	if err := r.checkExpiry(context.Background(), state); err == nil || !strings.Contains(err.Error(), "not due") {
		t.Fatalf("early expiry check: %v", err)
	}
	state.Resource = "https://other.invalid" + testTUS + "/test"
	if err := r.checkExpiry(context.Background(), state); err == nil || !strings.Contains(err.Error(), "outside configured endpoint") {
		t.Fatalf("foreign resource: %v", err)
	}
	state.Resource = tus.String() + "/test"
	state.Expires = expiry.Add(-2 * time.Hour)
	if err := r.checkExpiry(context.Background(), state); err == nil || !strings.Contains(err.Error(), "original grant") {
		t.Fatalf("changed expiry: %v", err)
	}
	if _, err := r.key("../live.pdf"); err == nil {
		t.Fatal("unexpected key allowed")
	}
}

func TestExpiryFollowUpUsesOriginalResourceAndExactCleanup(t *testing.T) {
	expiry := time.Now().Add(-time.Minute).Truncate(time.Second)
	token := fakeGrant(t, "expiry.pdf", expiry)
	var calls []string
	var evidence bytes.Buffer
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls = append(calls, req.Method+" "+req.URL.Path)
		if strings.HasPrefix(req.URL.Path, testTUS) {
			if req.Header.Get("X-Signature") != token || req.Header.Get("Apikey") != "" {
				t.Error("original signed grant required")
			}
			body, _ := io.ReadAll(req.Body)
			if req.Method == http.MethodPatch {
				if req.Header.Get("Upload-Offset") != "32" || !bytes.Equal(body, syntheticPDF('E')[32:]) {
					t.Error("PATCH must resume from the pre-expiry offset")
				}
			} else if req.Method != http.MethodPost || !bytes.Equal(body, syntheticPDF('E')[:16]) {
				t.Error("POST must repeat the pre-expiry creation control")
			}
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"statusCode":"403","message":"JWT expired","token":"fake-secret-value"}`)
			return
		}
		if req.Method == http.MethodGet {
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(200)
	}))
	defer server.Close()
	tus, _ := url.Parse(server.URL + testTUS)
	r := run{id: testRunID, origin: server.URL, tus: tus, client: server.Client(), secret: "private-key", out: &evidence}
	state := expiryState{Run: testRunID, Token: token, Resource: tus.String() + "/original", Offset: 32, Expires: expiry}
	if err := r.checkExpiry(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	prefix := "/storage/v1/object/" + bucket + "/qualification/r1/" + testRunID + "/"
	expected := []string{
		"POST " + testTUS, "PATCH " + testTUS + "/original",
		"DELETE " + prefix + "expiry.pdf", "GET " + prefix + "expiry.pdf",
		"DELETE " + prefix + "race.pdf", "GET " + prefix + "race.pdf",
	}
	if strings.Join(calls, "\n") != strings.Join(expected, "\n") {
		t.Fatalf("unexpected request sequence: %v", calls)
	}
	if strings.Contains(evidence.String(), "fake-secret-value") || !strings.Contains(evidence.String(), `"auth_result":"expired"`) {
		t.Fatal("provider evidence did not filter the provider body")
	}
}
