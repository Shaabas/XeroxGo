package main

import (
	"crypto/hmac"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"xeroxgo/cloud-backend/internal/store"
)

const (
	staffSessionCookieName = "xeroxgo_staff_session"

	maxLoginRequestBytes = 8 * 1024
	rateLimitWindow      = 15 * time.Minute
	maxIPAttempts        = 5
	maxUserAttempts      = 10
	maxRateLimitKeys     = 2000
)

type loginRateLimiter struct {
	mu           sync.Mutex
	ipAttempts   map[string][]time.Time
	userAttempts map[string][]time.Time
}

func newLoginRateLimiter() *loginRateLimiter {
	return &loginRateLimiter{
		ipAttempts:   make(map[string][]time.Time),
		userAttempts: make(map[string][]time.Time),
	}
}

func pruneExpiredEntries(m map[string][]time.Time, cutoff time.Time) {
	for k, times := range m {
		var valid []time.Time
		for _, t := range times {
			if t.After(cutoff) {
				valid = append(valid, t)
			}
		}
		if len(valid) == 0 {
			delete(m, k)
		} else {
			m[k] = valid
		}
	}
}

func ensureMapCapacity(m map[string][]time.Time, key string, limit int, cutoff time.Time) bool {
	if _, exists := m[key]; exists {
		return true
	}
	if len(m) < maxRateLimitKeys {
		return true
	}
	pruneExpiredEntries(m, cutoff)
	if len(m) < maxRateLimitKeys {
		return true
	}
	// Evict only unblocked entries (below threshold); never evict actively blocked keys.
	for k, times := range m {
		if len(times) < limit {
			delete(m, k)
			if len(m) < maxRateLimitKeys {
				return true
			}
		}
	}
	return len(m) < maxRateLimitKeys
}

func filterRecent(times []time.Time, cutoff time.Time) []time.Time {
	var recent []time.Time
	for _, t := range times {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	return recent
}

// admit atomically checks and reserves a login attempt slot before bcrypt verification.
// Concurrent requests cannot bypass the configured limits.
func (l *loginRateLimiter) admit(ip, username string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-rateLimitWindow)

	recentIP := filterRecent(l.ipAttempts[ip], cutoff)
	if len(recentIP) > 0 {
		l.ipAttempts[ip] = recentIP
	} else {
		delete(l.ipAttempts, ip)
	}
	if len(recentIP) >= maxIPAttempts {
		return false
	}

	normUser := strings.ToLower(strings.TrimSpace(username))
	var recentUser []time.Time
	if normUser != "" {
		recentUser = filterRecent(l.userAttempts[normUser], cutoff)
		if len(recentUser) > 0 {
			l.userAttempts[normUser] = recentUser
		} else {
			delete(l.userAttempts, normUser)
		}
		if len(recentUser) >= maxUserAttempts {
			return false
		}
	}

	if !ensureMapCapacity(l.ipAttempts, ip, maxIPAttempts, cutoff) {
		return false
	}
	if normUser != "" && !ensureMapCapacity(l.userAttempts, normUser, maxUserAttempts, cutoff) {
		return false
	}

	l.ipAttempts[ip] = append(recentIP, now)
	if normUser != "" {
		l.userAttempts[normUser] = append(recentUser, now)
	}
	return true
}

func (l *loginRateLimiter) clear(ip, username string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.ipAttempts, ip)
	normUser := strings.ToLower(strings.TrimSpace(username))
	if normUser != "" {
		delete(l.userAttempts, normUser)
	}
}

func (app *appServer) limiter() *loginRateLimiter {
	app.loginLimiterOnce.Do(func() {
		if app.loginLimiter == nil {
			app.loginLimiter = newLoginRateLimiter()
		}
	})
	return app.loginLimiter
}

func setNoCacheHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, private")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
}

func (app *appServer) isTrustedIngress(r *http.Request) bool {
	if app.cfg == nil || app.cfg.proxySecret == "" {
		return false
	}
	reqSecret := strings.TrimSpace(r.Header.Get("X-XeroxGo-Proxy-Secret"))
	return hmac.Equal([]byte(reqSecret), []byte(app.cfg.proxySecret))
}

func (app *appServer) isSecureCookieRequest(r *http.Request) bool {
	if app.cfg == nil || !app.cfg.devMode {
		return true
	}
	if r.TLS != nil {
		return true
	}
	return app.isTrustedIngress(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (app *appServer) getClientIP(r *http.Request) string {
	if app.isTrustedIngress(r) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if len(parts) > 0 {
				candidate := strings.TrimSpace(parts[0])
				if ip := net.ParseIP(candidate); ip != nil {
					return ip.String()
				}
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			if ip := net.ParseIP(xri); ip != nil {
				return ip.String()
			}
		}
	}

	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

func (app *appServer) isSameOriginURL(rawURL string, r *http.Request) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		if r.TLS != nil && u.Scheme != "https" {
			return false
		}
		return true
	}
	origin := u.Scheme + "://" + u.Host
	if app.isTrustedIngress(r) && isAllowedOrigin(origin) {
		return true
	}
	return false
}

// requireSameOrigin enforces explicit same-origin validation for state-changing staff/admin requests.
// Missing or ambiguous origin evidence is rejected.
func (app *appServer) requireSameOrigin(w http.ResponseWriter, r *http.Request) bool {
	if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" {
		if !strings.EqualFold(sfs, "same-origin") {
			writeJSONError(w, http.StatusForbidden, "forbidden cross-site request")
			return false
		}
	}

	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if !app.isSameOriginURL(origin, r) {
			writeJSONError(w, http.StatusForbidden, "forbidden origin")
			return false
		}
		return true
	}

	if referer := strings.TrimSpace(r.Header.Get("Referer")); referer != "" {
		if !app.isSameOriginURL(referer, r) {
			writeJSONError(w, http.StatusForbidden, "forbidden referer origin")
			return false
		}
		return true
	}

	writeJSONError(w, http.StatusForbidden, "missing origin header")
	return false
}

func isStateChangingMethod(method string) bool {
	return method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch || method == http.MethodDelete
}

func (app *appServer) authenticateStaffRequest(r *http.Request) (*store.StaffUser, bool) {
	cookie, err := r.Cookie(staffSessionCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return nil, false
	}
	return app.db.ValidateStaffSession(r.Context(), cookie.Value)
}

func (app *appServer) requireStaff(w http.ResponseWriter, r *http.Request) (*store.StaffUser, bool) {
	setNoCacheHeaders(w)
	user, ok := app.authenticateStaffRequest(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return nil, false
	}
	if isStateChangingMethod(r.Method) && !app.requireSameOrigin(w, r) {
		return nil, false
	}
	return user, true
}

func (app *appServer) requireAdmin(w http.ResponseWriter, r *http.Request) (*store.StaffUser, bool) {
	user, ok := app.requireStaff(w, r)
	if !ok {
		return nil, false
	}
	if user.Role != store.StaffRoleAdmin {
		writeJSONError(w, http.StatusForbidden, "forbidden: administrator role required")
		return nil, false
	}
	return user, true
}

func (app *appServer) setStaffSessionCookie(w http.ResponseWriter, r *http.Request, token string, expiresAt time.Time) {
	maxAge := int(time.Until(expiresAt).Seconds())
	if maxAge < 0 {
		maxAge = 0
	}
	http.SetCookie(w, &http.Cookie{
		Name:     staffSessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  expiresAt,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   app.isSecureCookieRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
}

func (app *appServer) clearStaffSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     staffSessionCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   app.isSecureCookieRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
}

// handleStaffLogin handles POST /api/staff/login
func (app *appServer) handleStaffLogin(w http.ResponseWriter, r *http.Request) {
	setNoCacheHeaders(w)
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !app.requireSameOrigin(w, r) {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxLoginRequestBytes)
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	username := strings.TrimSpace(req.Username)
	if username == "" || len(username) > 64 || req.Password == "" || len([]byte(req.Password)) > store.MaxStaffPasswordBytes {
		writeJSONError(w, http.StatusBadRequest, "invalid credentials format")
		return
	}

	ip := app.getClientIP(r)
	lim := app.limiter()
	if !lim.admit(ip, username) {
		writeJSONError(w, http.StatusTooManyRequests, "too many failed login attempts, please try again in 15 minutes")
		return
	}

	user, token, expiresAt, err := app.db.LoginStaff(r.Context(), username, req.Password)
	if err != nil {
		if errors.Is(err, store.ErrInvalidCredentials) {
			writeJSONError(w, http.StatusUnauthorized, "invalid username or password")
			return
		}
		log.Printf("[ERROR] LoginStaff failed: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "authentication service unavailable")
		return
	}

	lim.clear(ip, username)
	app.setStaffSessionCookie(w, r, token, expiresAt)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"ok":         true,
		"username":   user.Username,
		"role":       user.Role,
		"enabled":    user.Enabled,
		"expires_at": expiresAt.Format(time.RFC3339),
	})
}

// handleStaffLogout handles POST /api/staff/logout
func (app *appServer) handleStaffLogout(w http.ResponseWriter, r *http.Request) {
	setNoCacheHeaders(w)
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !app.requireSameOrigin(w, r) {
		return
	}

	if cookie, err := r.Cookie(staffSessionCookieName); err == nil && strings.TrimSpace(cookie.Value) != "" {
		if err := app.db.RevokeStaffSession(r.Context(), cookie.Value); err != nil {
			log.Printf("[ERROR] RevokeStaffSession failed: %v", err)
			app.clearStaffSessionCookie(w, r)
			writeJSONError(w, http.StatusInternalServerError, "failed to revoke session")
			return
		}
	}

	app.clearStaffSessionCookie(w, r)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

// handleStaffMe handles GET /api/staff/me
func (app *appServer) handleStaffMe(w http.ResponseWriter, r *http.Request) {
	setNoCacheHeaders(w)
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	user, ok := app.requireStaff(w, r)
	if !ok {
		return
	}

	kiosksOnline := 0
	if app.hub != nil {
		kiosksOnline = app.hub.ConnectedKiosksCount()
	}

	assignedKiosks, err := app.db.GetStaffAssignedKiosks(r.Context(), user.Username)
	if err != nil {
		log.Printf("[ERROR] GetStaffAssignedKiosks failed: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "failed to load assigned kiosks")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"username":        user.Username,
		"role":            user.Role,
		"enabled":         user.Enabled,
		"kiosks_online":   kiosksOnline,
		"assigned_kiosks": assignedKiosks,
	})
}

// handleStaffPassword handles POST /api/staff/password
func (app *appServer) handleStaffPassword(w http.ResponseWriter, r *http.Request) {
	setNoCacheHeaders(w)
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	user, ok := app.requireStaff(w, r)
	if !ok {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxLoginRequestBytes)
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := app.db.UpdateStaffPassword(r.Context(), user.Username, req.CurrentPassword, req.NewPassword); err != nil {
		switch {
		case errors.Is(err, store.ErrInvalidCredentials):
			writeJSONError(w, http.StatusUnauthorized, "invalid current password")
		case errors.Is(err, store.ErrInvalidPassword):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, store.ErrConcurrentUpdate):
			writeJSONError(w, http.StatusConflict, err.Error())
		default:
			log.Printf("[ERROR] UpdateStaffPassword failed: %v", err)
			writeJSONError(w, http.StatusInternalServerError, "failed to update password")
		}
		return
	}

	app.clearStaffSessionCookie(w, r)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

// handleAdminStaff handles /api/admin/staff and /api/admin/staff/...
func (app *appServer) handleAdminStaff(w http.ResponseWriter, r *http.Request) {
	_, ok := app.requireAdmin(w, r)
	if !ok {
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/api/admin/staff")
	path = strings.Trim(path, "/")

	if path == "" {
		switch r.Method {
		case http.MethodGet:
			users, err := app.db.ListStaffUsers(r.Context())
			if err != nil {
				log.Printf("[ERROR] ListStaffUsers failed: %v", err)
				writeJSONError(w, http.StatusInternalServerError, "failed to list staff")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"staff": users})

		case http.MethodPost:
			r.Body = http.MaxBytesReader(w, r.Body, maxLoginRequestBytes)
			var req struct {
				Username string `json:"username"`
				Password string `json:"password"`
				Role     string `json:"role"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid request body")
				return
			}
			if strings.TrimSpace(req.Role) == "" {
				req.Role = store.StaffRoleAttendant
			}
			created, err := app.db.CreateStaffUser(r.Context(), req.Username, req.Password, req.Role)
			if err != nil {
				switch {
				case errors.Is(err, store.ErrStaffExists):
					writeJSONError(w, http.StatusConflict, err.Error())
				case errors.Is(err, store.ErrInvalidUsername), errors.Is(err, store.ErrInvalidPassword), errors.Is(err, store.ErrInvalidRole):
					writeJSONError(w, http.StatusBadRequest, err.Error())
				default:
					log.Printf("[ERROR] CreateStaffUser failed: %v", err)
					writeJSONError(w, http.StatusInternalServerError, "failed to create staff user")
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"user": created})

		default:
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}

	parts := strings.Split(path, "/")
	targetUsername := parts[0]

	if len(parts) == 2 && parts[1] == "status" {
		if r.Method != http.MethodPut && r.Method != http.MethodPost && r.Method != http.MethodPatch {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxLoginRequestBytes)
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if err := app.db.SetStaffEnabled(r.Context(), targetUsername, req.Enabled); err != nil {
			switch {
			case errors.Is(err, store.ErrStaffNotFound):
				writeJSONError(w, http.StatusNotFound, err.Error())
			case errors.Is(err, store.ErrLastEnabledAdmin):
				writeJSONError(w, http.StatusConflict, err.Error())
			default:
				log.Printf("[ERROR] SetStaffEnabled failed: %v", err)
				writeJSONError(w, http.StatusInternalServerError, "failed to update staff status")
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":       true,
			"username": targetUsername,
			"enabled":  req.Enabled,
		})
		return
	}

	if len(parts) == 2 && parts[1] == "role" {
		if r.Method != http.MethodPut && r.Method != http.MethodPost && r.Method != http.MethodPatch {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxLoginRequestBytes)
		var req struct {
			Role string `json:"role"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if err := app.db.UpdateStaffRole(r.Context(), targetUsername, req.Role); err != nil {
			switch {
			case errors.Is(err, store.ErrStaffNotFound):
				writeJSONError(w, http.StatusNotFound, err.Error())
			case errors.Is(err, store.ErrLastEnabledAdmin):
				writeJSONError(w, http.StatusConflict, err.Error())
			case errors.Is(err, store.ErrInvalidRole):
				writeJSONError(w, http.StatusBadRequest, err.Error())
			default:
				log.Printf("[ERROR] UpdateStaffRole failed: %v", err)
				writeJSONError(w, http.StatusInternalServerError, "failed to update staff role")
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		return
	}

	if len(parts) == 2 && parts[1] == "reset-password" {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxLoginRequestBytes)
		var req struct {
			NewPassword string `json:"new_password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if err := app.db.AdminResetStaffPassword(r.Context(), targetUsername, req.NewPassword); err != nil {
			switch {
			case errors.Is(err, store.ErrStaffNotFound):
				writeJSONError(w, http.StatusNotFound, err.Error())
			case errors.Is(err, store.ErrInvalidPassword):
				writeJSONError(w, http.StatusBadRequest, err.Error())
			default:
				log.Printf("[ERROR] AdminResetStaffPassword failed: %v", err)
				writeJSONError(w, http.StatusInternalServerError, "failed to reset password")
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		return
	}

	if len(parts) == 2 && parts[1] == "kiosks" {
		switch r.Method {
		case http.MethodGet:
			kiosks, err := app.db.GetStaffAssignedKiosks(r.Context(), targetUsername)
			if err != nil {
				log.Printf("[ERROR] GetStaffAssignedKiosks failed: %v", err)
				writeJSONError(w, http.StatusInternalServerError, "failed to load assigned kiosks")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"username": targetUsername,
				"kiosks":   kiosks,
			})

		case http.MethodPut:
			r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
			var req struct {
				KioskIDs []string `json:"kiosk_ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid request body")
				return
			}
			if err := app.db.SetStaffKiosks(r.Context(), targetUsername, req.KioskIDs); err != nil {
				switch {
				case errors.Is(err, store.ErrStaffNotFound), errors.Is(err, store.ErrKioskNotFound):
					writeJSONError(w, http.StatusNotFound, err.Error())
				default:
					log.Printf("[ERROR] SetStaffKiosks failed: %v", err)
					writeJSONError(w, http.StatusInternalServerError, "failed to update kiosk assignments")
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})

		case http.MethodPost:
			r.Body = http.MaxBytesReader(w, r.Body, maxLoginRequestBytes)
			var req struct {
				KioskID string `json:"kiosk_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid request body")
				return
			}
			if err := app.db.AssignKioskToStaff(r.Context(), targetUsername, req.KioskID); err != nil {
				switch {
				case errors.Is(err, store.ErrStaffNotFound), errors.Is(err, store.ErrKioskNotFound):
					writeJSONError(w, http.StatusNotFound, err.Error())
				default:
					log.Printf("[ERROR] AssignKioskToStaff failed: %v", err)
					writeJSONError(w, http.StatusInternalServerError, "failed to assign kiosk")
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})

		default:
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}

	if len(parts) == 3 && parts[1] == "kiosks" {
		if r.Method != http.MethodDelete {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		kioskID := parts[2]
		if err := app.db.UnassignKioskFromStaff(r.Context(), targetUsername, kioskID); err != nil {
			if errors.Is(err, store.ErrKioskNotFound) {
				writeJSONError(w, http.StatusNotFound, "assignment not found")
				return
			}
			log.Printf("[ERROR] UnassignKioskFromStaff failed: %v", err)
			writeJSONError(w, http.StatusInternalServerError, "failed to unassign kiosk")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		return
	}

	writeJSONError(w, http.StatusNotFound, "not found")
}

// handleAdminKiosks handles /api/admin/kiosks and /api/admin/kiosks/{kiosk_id}
func (app *appServer) handleAdminKiosks(w http.ResponseWriter, r *http.Request) {
	_, ok := app.requireAdmin(w, r)
	if !ok {
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/api/admin/kiosks")
	path = strings.Trim(path, "/")

	if path == "" {
		switch r.Method {
		case http.MethodGet:
			kiosks, err := app.db.ListKiosks(r.Context())
			if err != nil {
				log.Printf("[ERROR] ListKiosks failed: %v", err)
				writeJSONError(w, http.StatusInternalServerError, "failed to list kiosks")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"kiosks": kiosks})

		case http.MethodPost:
			r.Body = http.MaxBytesReader(w, r.Body, maxLoginRequestBytes)
			var req struct {
				KioskID     string `json:"kiosk_id"`
				DisplayName string `json:"display_name"`
				Location    string `json:"location"`
				Enabled     *bool  `json:"enabled"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid request body")
				return
			}
			enabled := true
			if req.Enabled != nil {
				enabled = *req.Enabled
			}
			created, err := app.db.CreateKiosk(r.Context(), req.KioskID, req.DisplayName, req.Location, enabled)
			if err != nil {
				switch {
				case errors.Is(err, store.ErrKioskExists):
					writeJSONError(w, http.StatusConflict, err.Error())
				case errors.Is(err, store.ErrInvalidKioskID):
					writeJSONError(w, http.StatusBadRequest, err.Error())
				default:
					log.Printf("[ERROR] CreateKiosk failed: %v", err)
					writeJSONError(w, http.StatusBadRequest, "invalid kiosk details")
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"kiosk": created})

		default:
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}

	if strings.Contains(path, "/") {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}

	kioskID := path
	if r.Method != http.MethodPut && r.Method != http.MethodPatch {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxLoginRequestBytes)
	var req struct {
		DisplayName string `json:"display_name"`
		Location    string `json:"location"`
		Enabled     *bool  `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	updated, err := app.db.UpdateKiosk(r.Context(), kioskID, req.DisplayName, req.Location, enabled)
	if err != nil {
		if errors.Is(err, store.ErrKioskNotFound) {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		log.Printf("[ERROR] UpdateKiosk failed: %v", err)
		writeJSONError(w, http.StatusBadRequest, "invalid kiosk details")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"kiosk": updated})
}
