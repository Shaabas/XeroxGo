package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
)

func (s *appServer) portalTestingEnabled(ctx context.Context) bool {
	if s.db == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, availabilityVerificationTimeout)
	defer cancel()
	enabled, err := s.db.PortalTestingEnabled(ctx)
	if err != nil {
		log.Printf("[PORTAL_TESTING] Failed to read setting: %v", err)
		return false
	}
	return enabled
}

// Only document preparation may bypass physical printer readiness.
// Order acceptance, payments and dispatch must continue using the normal gates.
func (s *appServer) checkPreparationPrinterCondition(ctx context.Context, kioskID string) *printerConditionError {
	if s.portalTestingEnabled(ctx) {
		return nil
	}
	_, err := s.checkPrinterCondition(kioskID)
	return err
}

func (s *appServer) handleAdminPortalTesting(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var enabled bool
	switch r.Method {
	case http.MethodGet:
		value, err := s.db.PortalTestingEnabled(r.Context())
		if err != nil {
			log.Printf("[PORTAL_TESTING] Failed to read setting: %v", err)
			writeJSONError(w, http.StatusServiceUnavailable, "portal testing setting unavailable")
			return
		}
		enabled = value
	case http.MethodPut:
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Enabled == nil {
			writeJSONError(w, http.StatusBadRequest, "enabled must be a boolean")
			return
		}
		enabled = *req.Enabled
		if err := s.db.SetPortalTesting(r.Context(), enabled); err != nil {
			log.Printf("[PORTAL_TESTING] Failed to save setting: %v", err)
			writeJSONError(w, http.StatusServiceUnavailable, "could not save portal testing setting")
			return
		}
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"enabled": enabled})
}
