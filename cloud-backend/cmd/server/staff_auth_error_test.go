package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"xeroxgo/cloud-backend/internal/store"
)

func TestF11_ValidateStaffSession_DistinguishesInvalidFromDBFailure(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "staff_err.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	if _, err := st.CreateStaffUser(ctx, "admin", "AdminStrongPass123!", store.StaffRoleAdmin); err != nil {
		t.Fatalf("CreateStaffUser: %v", err)
	}
	_, token, _, err := st.LoginStaff(ctx, "admin", "AdminStrongPass123!")
	if err != nil {
		t.Fatalf("LoginStaff: %v", err)
	}

	app := &appServer{
		db: st,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/staff/me", app.handleStaffMe)

	// 1. Valid session -> 200
	okReq := httptest.NewRequest(http.MethodGet, "/api/staff/me", nil)
	okReq.AddCookie(&http.Cookie{Name: staffSessionCookieName, Value: token})
	okRec := httptest.NewRecorder()
	mux.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid session, got %d: %s", okRec.Code, okRec.Body.String())
	}

	// 2. Invalid token -> 401
	badReq := httptest.NewRequest(http.MethodGet, "/api/staff/me", nil)
	badReq.AddCookie(&http.Cookie{Name: staffSessionCookieName, Value: "invalid-token"})
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid session, got %d", badRec.Code)
	}

	// 3. Closed DB -> ValidateStaffSessionWithError returns non-ErrInvalidSession error -> 503
	_ = st.Close()
	if _, err := st.ValidateStaffSessionWithError(ctx, token); err == nil || err == store.ErrInvalidSession {
		t.Fatalf("expected DB failure error, got %v", err)
	}

	dbErrReq := httptest.NewRequest(http.MethodGet, "/api/staff/me", nil)
	dbErrReq.AddCookie(&http.Cookie{Name: staffSessionCookieName, Value: token})
	dbErrRec := httptest.NewRecorder()
	mux.ServeHTTP(dbErrRec, dbErrReq)
	if dbErrRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 Service Unavailable on DB failure, got %d: %s", dbErrRec.Code, dbErrRec.Body.String())
	}
	_ = time.Second
}
