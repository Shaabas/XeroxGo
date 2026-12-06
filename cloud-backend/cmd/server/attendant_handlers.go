package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/cloud-backend/internal/ws"
	"xeroxgo/pkg/contracts"
)

type attendantMaintenanceDTO struct {
	SessionID         string `json:"session_id"`
	State             string `json:"state"`
	StartedBy         string `json:"started_by,omitempty"`
	StartInventorySeq uint64 `json:"start_inventory_seq"`
	LastCalibratedSeq uint64 `json:"last_calibrated_seq"`
	LastError         string `json:"last_error,omitempty"`
	StartedAtNS       int64  `json:"started_at_ns,omitempty"`
	UpdatedAtNS       int64  `json:"updated_at_ns,omitempty"`
}

type attendantEligibilityDTO struct {
	CanStartMaintenance bool   `json:"can_start_maintenance"`
	CanEndMaintenance   bool   `json:"can_end_maintenance"`
	CanRefill           bool   `json:"can_refill"`
	StartReason         string `json:"start_reason,omitempty"`
	EndReason           string `json:"end_reason,omitempty"`
	RefillReason        string `json:"refill_reason,omitempty"`
}

type attendantKioskDTO struct {
	KioskID                string                  `json:"kiosk_id"`
	DisplayName            string                  `json:"display_name"`
	Location               string                  `json:"location"`
	Enabled                bool                    `json:"enabled"`
	Connected              bool                    `json:"connected"`
	TelemetryFresh         bool                    `json:"telemetry_fresh"`
	StatusCategory         string                  `json:"status_category"`
	EvaluatedHealth        string                  `json:"evaluated_health"`
	PaperTrayStatus        string                  `json:"paper_tray_status"`
	EstimatedSheets        int                     `json:"estimated_sheets"`
	ConfiguredTrayCapacity int                     `json:"configured_tray_capacity"`
	EffectiveCapacity      int                     `json:"effective_capacity"`
	EffectiveStock         int                     `json:"effective_stock"`
	InventoryCalibrated    bool                    `json:"inventory_calibrated"`
	InventorySeq           uint64                  `json:"inventory_seq"`
	AvailabilityCode       string                  `json:"availability_code"`
	AvailabilityReason     string                  `json:"availability_reason"`
	FaultGuidance          string                  `json:"fault_guidance,omitempty"`
	UpdatedAt              *time.Time              `json:"updated_at,omitempty"`
	Maintenance            attendantMaintenanceDTO `json:"maintenance"`
	Eligibility            attendantEligibilityDTO `json:"eligibility"`
}

func (app *appServer) buildAttendantKioskDTO(ctx context.Context, k store.Kiosk, m store.KioskMaintenance) attendantKioskDTO {
	dto := attendantKioskDTO{
		KioskID:         k.KioskID,
		DisplayName:     k.DisplayName,
		Location:        k.Location,
		Enabled:         k.Enabled,
		StatusCategory:  "OFFLINE",
		EvaluatedHealth: string(contracts.EvaluatedHealthUnverified),
		PaperTrayStatus: "UNKNOWN",
		Maintenance: attendantMaintenanceDTO{
			SessionID:         m.SessionID,
			State:             m.State,
			StartedBy:         m.StartedBy,
			StartInventorySeq: m.StartInventorySeq,
			LastCalibratedSeq: m.LastCalibratedSeq,
			LastError:         m.LastError,
			StartedAtNS:       m.StartedAtNS,
			UpdatedAtNS:       m.UpdatedAtNS,
		},
	}
	if dto.Maintenance.State == "" {
		dto.Maintenance.State = contracts.MaintenanceNone
	}

	var connected, hasHealth bool
	var health contracts.PrinterHealth
	var decision contracts.AvailabilityDecision
	if app.hub != nil {
		connected, health, hasHealth, decision = app.hub.EvaluateKioskAvailability(k.KioskID)
	} else {
		decision = contracts.AvailabilityDecision{Code: "PRINTER_OFFLINE", Reason: "communication hub unavailable"}
	}

	dto.Connected = connected
	dto.AvailabilityCode = decision.Code
	dto.AvailabilityReason = decision.Reason
	dto.EffectiveStock = decision.EffectiveStock

	now := time.Now().UTC()
	if hasHealth {
		dto.EvaluatedHealth = string(health.EvaluatedHealth)
		dto.PaperTrayStatus = health.PaperTrayStatus
		dto.EstimatedSheets = health.EstimatedSheets
		dto.ConfiguredTrayCapacity = health.ConfiguredTrayCapacity
		dto.InventoryCalibrated = health.InventoryCalibrated
		dto.InventorySeq = health.InventorySeq
		if !health.UpdatedAt.IsZero() {
			t := health.UpdatedAt
			dto.UpdatedAt = &t
		}
		if health.ConfiguredTrayCapacity > 0 {
			dto.EffectiveCapacity = contracts.EffectiveTrayCapacity(health.ConfiguredTrayCapacity, health.InputTrayCapacity, health.InputTrayCapacityKnown)
		}
		if okFresh, _, _ := contracts.ValidateHealthEvidenceFreshness(health, now, ws.DefaultTelemetryFreshnessWindow); okFresh {
			dto.TelemetryFresh = true
		}
		dto.FaultGuidance = safeOperatorGuidance(health)
	}

	switch {
	case dto.Maintenance.State != contracts.MaintenanceNone:
		dto.StatusCategory = "MAINTENANCE"
	case !connected:
		dto.StatusCategory = "OFFLINE"
	case !hasHealth || !dto.TelemetryFresh || health.EvaluatedHealth == contracts.EvaluatedHealthUnverified:
		dto.StatusCategory = "STALE"
	case health.EvaluatedHealth == contracts.EvaluatedHealthFault || !decision.Available:
		if decision.Code == "MAINTENANCE_ACTIVE" {
			dto.StatusCategory = "MAINTENANCE"
		} else {
			dto.StatusCategory = "FAULT"
		}
	default:
		dto.StatusCategory = "READY"
	}

	blockingReason, _, blockErr := app.db.HasBlockingWorkForMaintenance(ctx, k.KioskID)
	if blockErr != nil {
		blockingReason = "failed to verify active work"
	}

	// Start eligibility
	switch {
	case dto.Maintenance.State == contracts.MaintenanceActive:
		dto.Eligibility.StartReason = "maintenance is already active"
	case dto.Maintenance.State == contracts.MaintenanceStarting:
		dto.Eligibility.StartReason = "maintenance start is already in progress"
	case dto.Maintenance.State == contracts.MaintenanceEnding || dto.Maintenance.State == contracts.MaintenanceEndUncertain || dto.Maintenance.State == contracts.MaintenanceReleasePending:
		dto.Eligibility.StartReason = "maintenance end or release is unresolved"
	case !connected:
		dto.Eligibility.StartReason = "kiosk is offline"
	case !hasHealth || !dto.TelemetryFresh:
		dto.Eligibility.StartReason = "fresh kiosk telemetry is required"
	case blockingReason != "":
		dto.Eligibility.StartReason = blockingReason
	default:
		dto.Eligibility.CanStartMaintenance = true
	}

	// Refill eligibility
	switch {
	case dto.Maintenance.State == contracts.MaintenanceStarting ||
		dto.Maintenance.State == contracts.MaintenanceEnding ||
		dto.Maintenance.State == contracts.MaintenanceReleasePending ||
		dto.Maintenance.State == contracts.MaintenanceStartUncertain ||
		dto.Maintenance.State == contracts.MaintenanceEndUncertain:
		dto.Eligibility.RefillReason = "maintenance transition is unresolved"
	case !connected:
		dto.Eligibility.RefillReason = "kiosk is offline"
	case !hasHealth || !dto.TelemetryFresh:
		dto.Eligibility.RefillReason = "fresh kiosk telemetry is required"
	case dto.EffectiveCapacity <= 0:
		dto.Eligibility.RefillReason = "tray capacity unavailable"
	case blockingReason != "":
		dto.Eligibility.RefillReason = blockingReason
	default:
		dto.Eligibility.CanRefill = true
	}

	// End eligibility
	switch {
	case dto.Maintenance.State != contracts.MaintenanceActive &&
		dto.Maintenance.State != contracts.MaintenanceEndUncertain &&
		dto.Maintenance.State != contracts.MaintenanceEnding &&
		dto.Maintenance.State != contracts.MaintenanceReleasePending:
		dto.Eligibility.EndReason = "maintenance is not active"
	case !connected:
		dto.Eligibility.EndReason = "kiosk is offline"
	case !hasHealth || !dto.TelemetryFresh:
		dto.Eligibility.EndReason = "fresh healthy kiosk telemetry is required"
	case health.EvaluatedHealth != contracts.EvaluatedHealthHealthy:
		dto.Eligibility.EndReason = "printer hardware is not healthy"
	case !dto.InventoryCalibrated || dto.InventorySeq <= dto.Maintenance.StartInventorySeq:
		dto.Eligibility.EndReason = "exact loaded-sheet calibration required after maintenance start"
	default:
		dto.Eligibility.CanEndMaintenance = true
	}

	return dto
}

func safeOperatorGuidance(h contracts.PrinterHealth) string {
	var notes []string
	if h.PaperJam {
		notes = append(notes, "Clear paper jam, close covers, and verify paper path before calibrating.")
	}
	if h.CoverOpen {
		notes = append(notes, "Close printer cover securely.")
	}
	if h.OutputBinFull {
		notes = append(notes, "Empty the printer output bin.")
	}
	if strings.EqualFold(strings.TrimSpace(h.PaperTrayStatus), "EMPTY") {
		notes = append(notes, "Load A4 paper into tray and enter exact sheet count.")
	} else if !h.InventoryCalibrated {
		notes = append(notes, "Perform exact loaded-sheet calibration before ending maintenance.")
	}
	if !h.ExecutionSafe && strings.TrimSpace(h.ExecutionSafetyReason) != "" {
		notes = append(notes, h.ExecutionSafetyReason)
	}
	if len(notes) == 0 && strings.TrimSpace(h.ErrorMessage) != "" {
		notes = append(notes, h.ErrorMessage)
	}
	return strings.Join(notes, " ")
}

func writeAttendantJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (app *appServer) handleAttendantKiosks(w http.ResponseWriter, r *http.Request) {
	user, ok := app.requireStaff(w, r)
	if !ok {
		return
	}

	if r.URL.Path == "/api/attendant/kiosks" {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		items, err := app.db.ListAuthorizedKiosksWithMaintenance(r.Context(), user)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to list kiosks")
			return
		}
		dtos := make([]attendantKioskDTO, 0, len(items))
		for _, item := range items {
			dtos = append(dtos, app.buildAttendantKioskDTO(r.Context(), item.Kiosk, item.Maintenance))
		}
		writeAttendantJSON(w, http.StatusOK, map[string]interface{}{"kiosks": dtos})
		return
	}

	rest := strings.TrimPrefix(r.URL.Path, "/api/attendant/kiosks/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		http.NotFound(w, r)
		return
	}
	kioskID := strings.TrimSpace(parts[0])

	kiosk, authorized, err := app.db.IsStaffAuthorizedForKiosk(r.Context(), user, kioskID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "authorization check failed")
		return
	}
	if kiosk == nil {
		writeJSONError(w, http.StatusNotFound, "kiosk not found")
		return
	}
	if !authorized {
		writeJSONError(w, http.StatusForbidden, "forbidden: kiosk not enabled or not assigned")
		return
	}

	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		maint, err := app.db.GetKioskMaintenance(r.Context(), kioskID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to load maintenance state")
			return
		}
		writeAttendantJSON(w, http.StatusOK, map[string]interface{}{
			"kiosk": app.buildAttendantKioskDTO(r.Context(), *kiosk, *maint),
		})
		return
	}

	if len(parts) == 3 && parts[1] == "maintenance" && parts[2] == "start" {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if app.hub == nil {
			writeJSONError(w, http.StatusInternalServerError, "communication hub unavailable")
			return
		}
		opCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		maint, err := app.hub.StartMaintenance(opCtx, kioskID, user.Username)
		if err != nil {
			status := http.StatusConflict
			if errors.Is(err, store.ErrMaintenanceBlocked) || errors.Is(err, store.ErrMaintenanceConflict) {
				status = http.StatusConflict
			}
			writeJSONError(w, status, err.Error())
			return
		}
		writeAttendantJSON(w, http.StatusOK, map[string]interface{}{
			"ok":    true,
			"kiosk": app.buildAttendantKioskDTO(r.Context(), *kiosk, *maint),
		})
		return
	}

	if len(parts) == 3 && parts[1] == "maintenance" && parts[2] == "end" {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if app.hub == nil {
			writeJSONError(w, http.StatusInternalServerError, "communication hub unavailable")
			return
		}
		var reqBody struct {
			MaintenanceSessionID string `json:"maintenance_session_id"`
			SessionID            string `json:"session_id"`
		}
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
				writeJSONError(w, http.StatusBadRequest, "malformed maintenance_end JSON payload")
				return
			}
		}
		expectedSessID := strings.TrimSpace(reqBody.MaintenanceSessionID)
		if expectedSessID == "" {
			expectedSessID = strings.TrimSpace(reqBody.SessionID)
		}
		if expectedSessID == "" {
			writeJSONError(w, http.StatusBadRequest, "maintenance_session_id is required to end maintenance")
			return
		}
		opCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		maint, err := app.hub.EndMaintenance(opCtx, kioskID, expectedSessID)
		if err != nil {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		writeAttendantJSON(w, http.StatusOK, map[string]interface{}{
			"ok":    true,
			"kiosk": app.buildAttendantKioskDTO(r.Context(), *kiosk, *maint),
		})
		return
	}

	if len(parts) == 2 && parts[1] == "refill" {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if blockingReason, _, err := app.db.HasBlockingWorkForMaintenance(r.Context(), kioskID); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to verify active work")
			return
		} else if blockingReason != "" {
			writeJSONError(w, http.StatusConflict, blockingReason)
			return
		}
		app.executeKioskRefill(w, r, kioskID, "")
		return
	}

	http.NotFound(w, r)
}
