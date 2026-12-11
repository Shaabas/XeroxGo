package ws

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"xeroxgo/cloud-backend/internal/store"
	"xeroxgo/pkg/contracts"
)

const (
	// DefaultTelemetryFreshnessWindow is the canonical maximum age (6s) for both
	// printer observation UpdatedAt and cloud server receipt time.
	DefaultTelemetryFreshnessWindow = 6 * time.Second
	// FutureHealthTimestampTolerance bounds acceptable clock skew on incoming timestamps.
	FutureHealthTimestampTolerance = 5 * time.Second
)

type wireMessage struct {
	Type                 string                      `json:"type"`
	Job                  *contracts.PrintJobCommand  `json:"job,omitempty"`
	Progress             *contracts.JobProgressEvent `json:"progress,omitempty"`
	Health               *contracts.PrinterHealth    `json:"health,omitempty"`
	Ads                  []contracts.AdItem          `json:"ads,omitempty"`
	Sheets               *int                        `json:"sheets,omitempty"`
	RequestID            string                      `json:"request_id,omitempty"`
	MaintenanceSessionID string                      `json:"maintenance_session_id,omitempty"`
	MaintenanceState     string                      `json:"maintenance_state,omitempty"`
	StartedBy            string                      `json:"started_by,omitempty"`
	OK                   bool                        `json:"ok,omitempty"`
	Calibrated           bool                        `json:"calibrated,omitempty"`
	InventorySeq         uint64                      `json:"inventory_seq,omitempty"`
	OutcomeVersion       int64                       `json:"outcome_version,omitempty"`
	Error                string                      `json:"error,omitempty"`
}

type pendingRefillOp struct {
	reqID           string
	requestedSheets int
	initialSeq      uint64
	ch              chan error
}

type pendingMaintenanceAck struct {
	opType    string
	reqID     string
	sessionID string
	state     string
	seq       uint64
	ok        bool
	errMsg    string
}

type pendingMaintenanceOp struct {
	opType    string
	reqID     string
	sessionID string
	ch        chan pendingMaintenanceAck
}

type sessionHealthEntry struct {
	health     contracts.PrinterHealth
	receivedAt time.Time
}

type kioskSession struct {
	kioskID string
	conn    *websocket.Conn
	sendMu  sync.Mutex
	closed  chan struct{}

	healthMu        sync.Mutex
	latestHealth    *sessionHealthEntry
	pendingRefill   *pendingRefillOp
	pendingMaint    *pendingMaintenanceOp
	hasInventory    bool
	inventory       contracts.InventorySnapshot
	expiryTimer     *time.Timer
	expiryTimerGen  uint64
	lastSentSweepAt time.Time

	dispatchMu           sync.Mutex
	initialReconnectDone atomic.Bool
	reconcileRetryNeeded atomic.Bool
	inactive             atomic.Bool
	lastTimingLogUnix    atomic.Int64
}

func (s *kioskSession) shouldLogTiming(now time.Time) bool {
	if s == nil {
		return false
	}
	const minInterval = 5 * time.Second
	nowNS := now.UnixNano()
	prev := s.lastTimingLogUnix.Load()
	if prev > 0 && nowNS-prev < int64(minInterval) {
		return false
	}
	return s.lastTimingLogUnix.CompareAndSwap(prev, nowNS)
}

const maxInvalidationRetries = 20

type invalidationState struct {
	nextGen       uint64
	pendingGen    uint64
	retryTimer    *time.Timer
	inFlight      bool
	lastAttemptAt time.Time
}

// Hub manages active WebSocket connections from kiosks and relays jobs,
// progress events, and connection-bound canonical printer health telemetry.
type Hub struct {
	db             *store.Store
	mu             sync.RWMutex
	resetMu        sync.Mutex
	sessions       map[string]*kioskSession
	kioskSecret    []byte
	policyMu       sync.RWMutex
	policy         contracts.ProductCapabilityPolicy
	reserveMapMu   sync.Mutex
	reserveLocks   map[string]*sync.Mutex
	invalidationMu sync.Mutex
	invalidations  map[string]*invalidationState
	closed         atomic.Bool
	refillSeq      atomic.Uint64
	maintSeq       atomic.Uint64
	maintMu        sync.RWMutex
	adSyncMu       sync.Mutex
	maintStates    map[string]string
	staleSentGrace time.Duration
}

const defaultStaleSentGrace = 5 * time.Second

func (h *Hub) staleSentGraceDuration() time.Duration {
	if h != nil && h.staleSentGrace > 0 {
		return h.staleSentGrace
	}
	return defaultStaleSentGrace
}

// NewHub creates and initializes a new cloud WebSocket hub.
func NewHub(db *store.Store) *Hub {
	return &Hub{
		db:            db,
		sessions:      make(map[string]*kioskSession),
		policy:        contracts.DefaultDemoProductPolicy(),
		reserveLocks:  make(map[string]*sync.Mutex),
		invalidations: make(map[string]*invalidationState),
	}
}

// Close stops background invalidation retry timers cleanly during shutdown.
func (h *Hub) Close() {
	if h == nil {
		return
	}
	h.closed.Store(true)
	h.invalidationMu.Lock()
	for _, st := range h.invalidations {
		if st != nil && st.retryTimer != nil {
			st.retryTimer.Stop()
			st.retryTimer = nil
		}
	}
	h.invalidationMu.Unlock()
}

// LockKioskReservation acquires the per-kiosk ordering boundary mutex used to serialize
// reservation inventory-read+commit against the start of paper calibration.
func (h *Hub) LockKioskReservation(kioskID string) func() {
	if h == nil {
		return func() {}
	}
	h.reserveMapMu.Lock()
	if h.reserveLocks == nil {
		h.reserveLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := h.reserveLocks[kioskID]
	if !ok {
		mu = &sync.Mutex{}
		h.reserveLocks[kioskID] = mu
	}
	h.reserveMapMu.Unlock()

	mu.Lock()
	return mu.Unlock
}

// SetProductPolicy sets the canonical product capability policy enforced during dispatch and reconciliation.
func (h *Hub) SetProductPolicy(policy contracts.ProductCapabilityPolicy) {
	if h == nil {
		return
	}
	h.policyMu.Lock()
	h.policy = policy
	h.policyMu.Unlock()
}

func (h *Hub) productPolicy() contracts.ProductCapabilityPolicy {
	if h == nil {
		return contracts.DefaultDemoProductPolicy()
	}
	h.policyMu.RLock()
	p := h.policy
	h.policyMu.RUnlock()
	return p
}

// SetKioskSecret sets the pre-shared secret used to authenticate kiosk connections.
func (h *Hub) SetKioskSecret(secret []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.kioskSecret = secret
}

func (h *Hub) isActiveSession(kioskID string, sess *kioskSession) bool {
	if h == nil || sess == nil || sess.inactive.Load() {
		return false
	}
	h.mu.RLock()
	cur := h.sessions[kioskID]
	h.mu.RUnlock()
	return cur == sess
}

// ServeHTTP handles incoming WebSocket connection upgrades at /ws?kiosk_id=<id>.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	kioskID := strings.TrimSpace(r.URL.Query().Get("kiosk_id"))
	if kioskID == "" {
		http.Error(w, "kiosk_id required", http.StatusBadRequest)
		return
	}

	h.mu.RLock()
	expectedSecret := h.kioskSecret
	h.mu.RUnlock()

	if len(expectedSecret) > 0 {
		var token string
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
		if token == "" {
			token = strings.TrimSpace(r.URL.Query().Get("token"))
		}
		if token == "" {
			token = strings.TrimSpace(r.URL.Query().Get("secret"))
		}
		if !hmac.Equal([]byte(token), expectedSecret) {
			http.Error(w, "unauthorized kiosk", http.StatusUnauthorized)
			return
		}
	}

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()

	conn.SetReadLimit(1024 * 1024)

	// New connections begin strictly unverified (latestHealth == nil).
	sess := &kioskSession{
		kioskID: kioskID,
		conn:    conn,
		closed:  make(chan struct{}),
	}

	var replacedOld *kioskSession
	h.resetMu.Lock()
	h.mu.Lock()
	if old, exists := h.sessions[kioskID]; exists {
		old.inactive.Store(true)
		replacedOld = old
	}
	h.sessions[kioskID] = sess
	h.mu.Unlock()
	h.resetMu.Unlock()
	if h.db != nil {
		if m, mErr := h.db.GetKioskMaintenance(context.Background(), kioskID); mErr != nil {
			h.setKioskMaintenanceMem(kioskID, contracts.MaintenanceStartUncertain)
		} else if m != nil {
			h.setKioskMaintenanceMem(kioskID, m.State)
		}
	}
	if replacedOld != nil {
		replacedOld.healthMu.Lock()
		replacedOld.expiryTimerGen++
		if replacedOld.expiryTimer != nil {
			replacedOld.expiryTimer.Stop()
			replacedOld.expiryTimer = nil
		}
		replacedOld.healthMu.Unlock()
		if replacedOld.conn != nil {
			go func(c *websocket.Conn) {
				_ = c.Close(websocket.StatusPolicyViolation, "replaced by new connection")
			}(replacedOld.conn)
		}
	}
	// On every new kiosk connection (including after backend restart), invalidate any obsolete
	// persisted unpaid checkout sessions before restoring customer admission.
	h.triggerUnpaidInvalidation(kioskID)
	log.Printf("[HUB] Kiosk connected (unverified readiness): %q (client IP: %s)", kioskID, r.RemoteAddr)

	defer func() {
		sess.healthMu.Lock()
		sess.expiryTimerGen++
		if sess.expiryTimer != nil {
			sess.expiryTimer.Stop()
			sess.expiryTimer = nil
		}
		sess.healthMu.Unlock()

		var wasActive bool
		h.mu.Lock()
		sess.inactive.Store(true)
		if h.sessions[kioskID] == sess {
			delete(h.sessions, kioskID)
			wasActive = true
		}
		h.mu.Unlock()
		close(sess.closed)
		if wasActive {
			h.triggerUnpaidInvalidation(kioskID)
		}
		log.Printf("[HUB] Kiosk disconnected: %q (active=%v)", kioskID, wasActive)
		_ = conn.Close(websocket.StatusNormalClosure, "session ended")
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Sync active ads on connection; pending dispatch intents intentionally wait until
	// verified healthy and execution-safe telemetry arrives on this exact session.
	if h.db != nil {
		h.adSyncMu.Lock()
		adDBCtx, adDBCancel := context.WithTimeout(ctx, 2*time.Second)
		activeAds, err := h.db.GetActiveAds(adDBCtx)
		adDBCancel()
		if err == nil && len(activeAds) > 0 {
			if tryLockMutex(ctx, &sess.sendMu, 200*time.Millisecond) {
				adWriteCtx, adWriteCancel := context.WithTimeout(ctx, 2*time.Second)
				_ = wsjson.Write(adWriteCtx, conn, wireMessage{Type: "sync_ads", Ads: activeAds})
				sess.sendMu.Unlock()
				adWriteCancel()
			}
		}
		h.adSyncMu.Unlock()
	}

	for {
		var msg wireMessage
		err := wsjson.Read(ctx, conn, &msg)
		if err != nil {
			break
		}
		readCompletedAt := time.Now()

		switch msg.Type {
		case "heartbeat":
			// Maintain connection liveness only; heartbeats never extend health readiness.
		case "ack", "job_ack":
			if !h.isActiveSession(kioskID, sess) {
				return
			}
			jobID := ""
			if msg.Progress != nil {
				jobID = msg.Progress.JobID
			}
			if jobID == "" && msg.Job != nil {
				jobID = msg.Job.JobID
			}
			if jobID != "" && h.db != nil {
				if msg.Progress != nil {
					if invErr := h.validateProgressInventory(sess, msg.Progress.Inventory); invErr != nil {
						log.Printf("[HUB] Rejecting job_ack with missing/malformed inventory for kiosk %s job %s: %v", kioskID, jobID, invErr)
						continue
					}
				}
				if err := h.db.MarkDispatchIntentAcknowledgedForKiosk(ctx, kioskID, jobID); err != nil {
					log.Printf("[HUB] Failed to acknowledge dispatch intent for kiosk %s job %s: %v", kioskID, jobID, err)
					continue
				}
				if msg.Progress != nil && msg.Progress.KioskID == kioskID && isValidJobStatus(msg.Progress.Status) && !msg.Progress.Timestamp.IsZero() {
					if !h.isActiveSession(kioskID, sess) {
						return
					}
					unlockReserve := h.LockKioskReservation(kioskID)
					if invErr := h.applySessionInventorySnapshot(sess, msg.Progress.Inventory); invErr != nil {
						unlockReserve()
						log.Printf("[HUB] Rejecting job_ack progress inventory for kiosk %s job %s: %v", kioskID, jobID, invErr)
						continue
					}
					upErr := h.db.UpdateJobProgress(ctx, *msg.Progress)
					unlockReserve()
					if upErr != nil {
						log.Printf("[HUB] Failed to apply job_ack progress for kiosk %s job %s: %v", kioskID, jobID, upErr)
					}
				}
			}
		case "progress":
			if !h.isActiveSession(kioskID, sess) {
				return
			}
			if msg.Progress == nil || msg.Progress.KioskID != kioskID {
				continue
			}
			if strings.TrimSpace(msg.Progress.JobID) == "" || !isValidJobStatus(msg.Progress.Status) || msg.Progress.Timestamp.IsZero() {
				continue
			}
			if invErr := h.validateProgressInventory(sess, msg.Progress.Inventory); invErr != nil {
				log.Printf("[HUB] Rejecting progress with missing/malformed inventory for kiosk %s job %s: %v", kioskID, msg.Progress.JobID, invErr)
				continue
			}
			if h.db != nil {
				unlockReserve := h.LockKioskReservation(kioskID)
				if invErr := h.applySessionInventorySnapshot(sess, msg.Progress.Inventory); invErr != nil {
					unlockReserve()
					log.Printf("[HUB] Rejecting progress inventory for kiosk %s job %s: %v", kioskID, msg.Progress.JobID, invErr)
					continue
				}
				upErr := h.db.UpdateJobProgress(ctx, *msg.Progress)
				unlockReserve()
				if upErr != nil {
					log.Printf("[HUB] Rejected/failed progress update for kiosk %s job %s: %v", kioskID, msg.Progress.JobID, upErr)
					continue
				}
				if msg.OutcomeVersion > 0 && h.isActiveSession(kioskID, sess) {
					ackMsg := wireMessage{
						Type: "progress_ack",
						Progress: &contracts.JobProgressEvent{
							JobID:   msg.Progress.JobID,
							KioskID: kioskID,
							Status:  msg.Progress.Status,
						},
						OutcomeVersion: msg.OutcomeVersion,
						OK:             true,
					}
					sess.sendMu.Lock()
					_ = wsjson.Write(ctx, conn, ackMsg)
					sess.sendMu.Unlock()
				}
			}
		case "health":
			h.handleHealthMessageTimed(ctx, kioskID, sess, msg.Health, readCompletedAt)
		case "refill_ack":
			h.handleRefillAck(kioskID, sess, msg)
		case "maintenance_start_ack", "maintenance_end_ack", "maintenance_release_ack":
			h.handleMaintenanceAck(kioskID, sess, msg)
		case "error":
			// Operational error
		default:
			// Ignore unexpected message type
		}
		if msg.Type != "health" && msg.Type != "heartbeat" {
			if procDur := time.Since(readCompletedAt); procDur > 250*time.Millisecond {
				if sess.shouldLogTiming(time.Now()) {
					log.Printf("[TELEMETRY_TIMING] side=cloud kiosk=%s msg_type=%s proc_ms=%d", kioskID, msg.Type, procDur.Milliseconds())
				}
			}
		}
	}
}

func classifyCloudHealthReason(accepted, ready bool, reason string) (rejected bool, category string) {
	rejected = !accepted
	if !accepted {
		switch {
		case strings.Contains(reason, "expired"):
			return true, "freshness_expired"
		case strings.Contains(reason, "lacks fresh required source evidence"), strings.Contains(reason, "freshness"), strings.Contains(reason, "evidence_freshness"):
			return true, "freshness_invalid"
		case strings.Contains(reason, "out-of-order"):
			return true, "out_of_order"
		case strings.Contains(reason, "equal-timestamp"):
			return true, "equal_timestamp"
		case strings.Contains(reason, "session inactive"):
			return true, "session_inactive"
		case strings.Contains(reason, "failed to reconcile"):
			return true, "db_error"
		case strings.Contains(reason, "malformed"):
			return true, "malformed_health"
		default:
			return true, "rejected_other"
		}
	}
	if !ready {
		return false, "not_ready"
	}
	return false, "ok"
}

func (h *Hub) handleHealthMessage(ctx context.Context, kioskID string, sess *kioskSession, incoming *contracts.PrinterHealth) {
	h.handleHealthMessageTimed(ctx, kioskID, sess, incoming, time.Now())
}

func (h *Hub) handleHealthMessageTimed(ctx context.Context, kioskID string, sess *kioskSession, incoming *contracts.PrinterHealth, readCompletedAt time.Time) {
	var readAge time.Duration
	var updatedAtStr string
	if incoming != nil && !incoming.UpdatedAt.IsZero() {
		readAge = readCompletedAt.UTC().Sub(incoming.UpdatedAt)
		updatedAtStr = incoming.UpdatedAt.Format(time.RFC3339Nano)
	}

	accepted, wasReady, ready, maintState, reason, valAge, dbMaintDur := h.applyCanonicalHealthFrameTimed(ctx, kioskID, sess, incoming, false)
	var reconcileDur time.Duration
	if accepted && maintState == contracts.MaintenanceReleasePending &&
		incoming != nil &&
		incoming.MaintenanceState == contracts.MaintenanceReleasePending &&
		incoming.MaintenanceSessionID != "" {
		go h.sendMaintenanceReleaseAsync(kioskID, sess, incoming.MaintenanceSessionID)
	} else if accepted && maintState == contracts.MaintenanceNone && ready && h.isActiveSession(kioskID, sess) {
		recStart := time.Now()
		h.reconcilePostHealthDispatches(ctx, kioskID, sess, wasReady, time.Now().UTC())
		reconcileDur = time.Since(recStart)
	}

	procDur := time.Since(readCompletedAt)
	freshRejected, reasonCat := classifyCloudHealthReason(accepted, ready, reason)
	if procDur > 500*time.Millisecond ||
		dbMaintDur > 250*time.Millisecond ||
		reconcileDur > 250*time.Millisecond ||
		readAge > 4*time.Second ||
		valAge > 4*time.Second ||
		freshRejected {
		if sess.shouldLogTiming(time.Now()) {
			log.Printf("[TELEMETRY_TIMING] side=cloud kiosk=%s updated_at=%s read_age_ms=%d val_age_ms=%d db_maint_ms=%d reconcile_ms=%d proc_ms=%d rejected=%v reason=%s",
				kioskID, updatedAtStr, readAge.Milliseconds(), valAge.Milliseconds(),
				dbMaintDur.Milliseconds(), reconcileDur.Milliseconds(), procDur.Milliseconds(),
				freshRejected, reasonCat,
			)
		}
	}
}

func (h *Hub) applyCanonicalHealthFrame(ctx context.Context, kioskID string, sess *kioskSession, incoming *contracts.PrinterHealth, fromMaintAck bool) (accepted bool, wasReady bool, ready bool, maintState string, reason string) {
	accepted, wasReady, ready, maintState, reason, _, _ = h.applyCanonicalHealthFrameTimed(ctx, kioskID, sess, incoming, fromMaintAck)
	return accepted, wasReady, ready, maintState, reason
}

func (h *Hub) applyCanonicalHealthFrameTimed(ctx context.Context, kioskID string, sess *kioskSession, incoming *contracts.PrinterHealth, fromMaintAck bool) (accepted bool, wasReady bool, ready bool, maintState string, reason string, valAge time.Duration, dbMaintDur time.Duration) {
	if !h.isActiveSession(kioskID, sess) || incoming == nil {
		return false, false, false, "", "session inactive or nil health", 0, 0
	}

	now := time.Now().UTC()
	if !incoming.UpdatedAt.IsZero() {
		valAge = now.Sub(incoming.UpdatedAt)
	}
	if err := validateHealthPayload(incoming, now); err != nil {
		log.Printf("[HUB] Ignoring malformed health telemetry from kiosk %q: %v", kioskID, err)
		return false, false, false, "", fmt.Sprintf("malformed health telemetry: %v", err), valAge, 0
	}

	snapshot := cloneHealth(*incoming)

	sess.healthMu.Lock()
	if sess.inactive.Load() {
		sess.healthMu.Unlock()
		return false, false, false, "", "session inactive", valAge, 0
	}
	recvAt := now
	if sess.latestHealth != nil {
		prev := sess.latestHealth
		wasReady, _ = isHealthEntryReady(prev, now)
		if snapshot.UpdatedAt.Before(prev.health.UpdatedAt) {
			sess.healthMu.Unlock()
			return false, wasReady, false, "", "out-of-order health timestamp", valAge, 0
		}
		// Equal-timestamp frames may revoke readiness or eligibility immediately, but must NEVER
		// extend freshness, restore previously revoked eligibility, or allow a downgrade in one
		// readiness dimension to inadvertently restore another.
		if snapshot.UpdatedAt.Equal(prev.health.UpdatedAt) {
			clamped, downgraded := clampEqualTimestampHealth(prev, snapshot, now)
			if !fromMaintAck && !downgraded {
				sess.healthMu.Unlock()
				return false, wasReady, false, "", "equal-timestamp health frame did not downgrade readiness", valAge, 0
			}
			// For correlated maintenance acknowledgments, retain conservative hardware clamping
			// (never restoring revoked safety/faults/freshness/admission) and preserve prev.receivedAt,
			// while allowing session-correlated maintenance lifecycle and inventory revision updates.
			snapshot = clamped
			recvAt = prev.receivedAt
		}
	}
	// Canonical inventory reconciliation: retain authoritative count, calibration, and revision
	// independently of latestHealth; older frames never restore stale stock and same-revision
	// frames never increase stock or restore previously revoked calibration.
	h.reconcileSessionInventoryLocked(sess, contracts.InventorySnapshot{
		EstimatedSheets:     snapshot.EstimatedSheets,
		InventoryCalibrated: snapshot.InventoryCalibrated,
		InventorySeq:        snapshot.InventorySeq,
	})
	snapshot.EstimatedSheets = sess.inventory.EstimatedSheets
	snapshot.InventoryCalibrated = sess.inventory.InventoryCalibrated
	snapshot.InventorySeq = sess.inventory.InventorySeq
	if !snapshot.InventoryCalibrated && strings.ToUpper(strings.TrimSpace(snapshot.PaperTrayStatus)) != "EMPTY" {
		snapshot.PaperTrayStatus = "UNKNOWN"
	}
	entry := &sessionHealthEntry{
		health:     snapshot,
		receivedAt: recvAt,
	}
	sess.latestHealth = entry
	ready, _ = isHealthEntryReady(entry, now)
	availOK := h.resyncSessionExpiryLocked(kioskID, sess, now)
	sess.healthMu.Unlock()

	if !availOK {
		h.triggerUnpaidInvalidation(kioskID)
	} else {
		h.retryPendingInvalidationIfIdle(kioskID)
	}

	maintState = contracts.MaintenanceNone
	if h.db != nil {
		dbStart := time.Now()
		m, recErr := h.db.ReconcileMaintenanceFromPi(
			ctx, kioskID,
			snapshot.MaintenanceState, snapshot.MaintenanceSessionID, snapshot.InventorySeq,
			snapshot.InventoryCalibrated, snapshot.LastCompletedMaintenanceSession, snapshot.LastCompletedMaintenanceInvSeq,
		)
		dbMaintDur = time.Since(dbStart)
		if recErr != nil {
			h.setKioskMaintenanceMem(kioskID, contracts.MaintenanceStartUncertain)
			log.Printf("[HUB] Failed reconciling maintenance state from Pi %s (failing closed): %v", kioskID, recErr)
			return false, wasReady, false, contracts.MaintenanceStartUncertain, fmt.Sprintf("failed to reconcile maintenance state: %v", recErr), valAge, dbMaintDur
		}
		if m != nil {
			maintState = m.State
			h.setKioskMaintenanceMem(kioskID, m.State)
		}
	}
	return true, wasReady, ready, maintState, "", valAge, dbMaintDur
}

func (h *Hub) reconcilePostHealthDispatches(ctx context.Context, kioskID string, sess *kioskSession, wasReady bool, now time.Time) {

	sweepInterval := h.staleSentGraceDuration()
	sweepStaleSent := false
	if sess.initialReconnectDone.Load() {
		sess.healthMu.Lock()
		if !sess.inactive.Load() && (sess.lastSentSweepAt.IsZero() || now.Sub(sess.lastSentSweepAt) >= sweepInterval) {
			sess.lastSentSweepAt = now
			sweepStaleSent = true
		}
		sess.healthMu.Unlock()
	}

	needReconcile := !wasReady || !sess.initialReconnectDone.Load() || sess.reconcileRetryNeeded.Load()
	if sweepStaleSent {
		resetCount, err := h.resetStaleUnacknowledgedDispatchIntents(ctx, kioskID, sess, now.Add(-sweepInterval).UnixNano())
		if err != nil {
			sess.reconcileRetryNeeded.Store(true)
			log.Printf("[HUB] Failed sweeping stale unacknowledged dispatch intents for kiosk %s: %v", kioskID, err)
			return
		}
		if resetCount > 0 {
			needReconcile = true
		}
	}

	if !sess.inactive.Load() && needReconcile {
		h.reconcilePendingDispatchOrders(ctx, kioskID, sess)
	}
}

func (h *Hub) resetStaleUnacknowledgedDispatchIntents(ctx context.Context, kioskID string, sess *kioskSession, staleBeforeNS int64) (int64, error) {
	if h.db == nil || !h.isActiveSession(kioskID, sess) {
		return 0, nil
	}
	h.resetMu.Lock()
	defer h.resetMu.Unlock()
	if !h.isActiveSession(kioskID, sess) {
		return 0, nil
	}
	resetCtx, resetCancel := context.WithTimeout(ctx, 2*time.Second)
	defer resetCancel()
	return h.db.ResetStaleUnacknowledgedDispatchIntents(resetCtx, kioskID, staleBeforeNS)
}

func (h *Hub) reconcilePendingDispatchOrders(ctx context.Context, kioskID string, sess *kioskSession) {
	if h.db == nil || !h.isActiveSession(kioskID, sess) {
		return
	}

	sess.dispatchMu.Lock()
	defer sess.dispatchMu.Unlock()

	if ready, _ := h.isSessionReadyForDispatch(sess, time.Now().UTC()); !ready || !h.isActiveSession(kioskID, sess) {
		return
	}

	if !sess.initialReconnectDone.Load() {
		h.resetMu.Lock()
		active := h.isActiveSession(kioskID, sess)
		var resetErr error
		if active {
			resetCtx, resetCancel := context.WithTimeout(ctx, 2*time.Second)
			resetErr = h.db.ResetUnacknowledgedDispatchIntents(resetCtx, kioskID)
			resetCancel()
		}
		h.resetMu.Unlock()
		if !active {
			return
		}
		if resetErr != nil {
			sess.reconcileRetryNeeded.Store(true)
			log.Printf("[HUB] Failed resetting unacknowledged dispatch intents for kiosk %s: %v", kioskID, resetErr)
			return
		}
		sess.initialReconnectDone.Store(true)
	}

	// Clear retry flag before loading/sending so concurrent SendJob failures during this
	// loop are preserved and never overwritten.
	sess.reconcileRetryNeeded.Store(false)

	pendingJobs, err := h.db.GetPendingDispatchOrders(ctx, kioskID)
	if err != nil {
		sess.reconcileRetryNeeded.Store(true)
		log.Printf("[HUB] Failed loading pending dispatch orders for kiosk %s: %v", kioskID, err)
		return
	}
	if len(pendingJobs) == 0 {
		return
	}

	log.Printf("[HUB] Reconciling %d pending dispatch orders for verified ready kiosk %s", len(pendingJobs), kioskID)
	for _, jobCmd := range pendingJobs {
		if ready, reason := h.isSessionReadyForDispatch(sess, time.Now().UTC()); !ready || !h.isActiveSession(kioskID, sess) {
			sess.reconcileRetryNeeded.Store(true)
			log.Printf("[HUB] Halting pending dispatch reconciliation for kiosk %s (%s)", kioskID, reason)
			break
		}
		if err := h.sendJobToSessionWithAuth(ctx, sess, jobCmd, true); err != nil {
			sess.reconcileRetryNeeded.Store(true)
			log.Printf("[HUB] Failed to dispatch pending job %s to kiosk %s: %v", jobCmd.JobID, kioskID, err)
			break
		}
		log.Printf("[HUB] Reconciled and dispatched pending job %s to kiosk %s", jobCmd.JobID, kioskID)
	}
}

func validateHealthPayload(h *contracts.PrinterHealth, now time.Time) error {
	if h == nil {
		return errors.New("nil health payload")
	}
	if !isValidHealthState(h.State) {
		return fmt.Errorf("invalid operational state %q", h.State)
	}
	if !isValidEvaluatedHealth(h.EvaluatedHealth) {
		return fmt.Errorf("invalid evaluated_health %q", h.EvaluatedHealth)
	}
	if !isValidTrayState(h.PaperTrayStatus) {
		return fmt.Errorf("invalid paper_tray_status %q", h.PaperTrayStatus)
	}
	switch h.NativeIPPAdmission {
	case "", contracts.AcceptingJobsUnknown, contracts.AcceptingJobsAccepting, contracts.AcceptingJobsNotAccepting:
	default:
		return fmt.Errorf("invalid native_ipp_admission %q", h.NativeIPPAdmission)
	}
	switch h.LocalCUPSAdmission {
	case "", contracts.AcceptingJobsUnknown, contracts.AcceptingJobsAccepting, contracts.AcceptingJobsNotAccepting:
	default:
		return fmt.Errorf("invalid local_cups_admission %q", h.LocalCUPSAdmission)
	}
	if h.UpdatedAt.IsZero() {
		return errors.New("updated_at must be non-zero")
	}
	if h.UpdatedAt.After(now.Add(FutureHealthTimestampTolerance)) {
		return fmt.Errorf("updated_at %s is in the future", h.UpdatedAt.Format(time.RFC3339))
	}
	if h.TonerLevelKnown {
		if h.TonerLevelPercent < 0 || h.TonerLevelPercent > 100 {
			return fmt.Errorf("toner_level_percent %d out of range [0,100]", h.TonerLevelPercent)
		}
	} else if h.TonerLevelPercent < -1 || h.TonerLevelPercent > 100 {
		return fmt.Errorf("unknown toner_level_percent %d invalid", h.TonerLevelPercent)
	}
	if h.DrumLifeKnown {
		if h.DrumLifePercent < 0 || h.DrumLifePercent > 100 {
			return fmt.Errorf("drum_life_percent %d out of range [0,100]", h.DrumLifePercent)
		}
	} else if h.DrumLifePercent < -1 || h.DrumLifePercent > 100 {
		return fmt.Errorf("unknown drum_life_percent %d invalid", h.DrumLifePercent)
	}
	if h.EvaluatedHealth == contracts.EvaluatedHealthHealthy {
		if ok, _, reason := contracts.ValidateHealthEvidenceFreshness(*h, now, DefaultTelemetryFreshnessWindow); !ok {
			return fmt.Errorf("HEALTHY payload lacks fresh required source evidence: %s", reason)
		}
		if !h.Online || h.State == "ERROR" || h.State == "OFFLINE" || h.State == "UNKNOWN" ||
			h.CoverOpen || h.PaperJam || h.OutputBinFull || h.PaperTrayStatus == "EMPTY" || len(h.BlockingReasons) > 0 {
			return errors.New("contradictory HEALTHY claim with active fault or non-ready state")
		}
	}
	return nil
}

func isHealthEntryReady(entry *sessionHealthEntry, now time.Time) (bool, string) {
	if entry == nil {
		return false, "no telemetry received on active connection"
	}
	if now.Sub(entry.receivedAt) > DefaultTelemetryFreshnessWindow {
		return false, "server receipt freshness expired (>6s)"
	}
	return contracts.ValidateReadyHealth(entry.health, now, DefaultTelemetryFreshnessWindow)
}

func (h *Hub) isSessionReadyForDispatch(sess *kioskSession, now time.Time) (bool, string) {
	if sess == nil {
		return false, "kiosk not connected"
	}
	sess.healthMu.Lock()
	entry := sess.latestHealth
	calUncertain := sess.pendingRefill != nil
	maintPending := sess.pendingMaint != nil
	var copied *sessionHealthEntry
	if entry != nil {
		c := cloneHealth(entry.health)
		if calUncertain {
			c.InventoryCalibrated = false
		}
		copied = &sessionHealthEntry{health: c, receivedAt: entry.receivedAt}
	}
	sess.healthMu.Unlock()
	if calUncertain {
		return false, "paper inventory calibration is pending"
	}
	if maintPending {
		return false, "kiosk maintenance transition is pending"
	}
	if sess.kioskID != "" && h.isKioskInMaintenanceMem(sess.kioskID) {
		return false, "kiosk is in preventative maintenance mode"
	}
	if copied != nil && (copied.health.MaintenanceActive || (copied.health.MaintenanceState != "" && copied.health.MaintenanceState != contracts.MaintenanceNone)) {
		return false, "kiosk telemetry reports active preventative maintenance"
	}
	return isHealthEntryReady(copied, now)
}

func admissionRestrictiveness(s contracts.AcceptingJobsStatus) int {
	switch s {
	case contracts.AcceptingJobsAccepting:
		return 0
	case contracts.AcceptingJobsNotAccepting:
		return 1
	default:
		return 2
	}
}

func clampEqualTimestampSourceFreshness(prev, snap contracts.SourceFreshness) contracts.SourceFreshness {
	if !prev.Available {
		snap.Available = false
	}
	if !prev.Fresh {
		snap.Fresh = false
	}
	if prev.ObservedAt == nil || prev.ObservedAt.IsZero() {
		snap.ObservedAt = nil
		snap.Fresh = false
	} else if snap.ObservedAt == nil || snap.ObservedAt.IsZero() || snap.ObservedAt.After(*prev.ObservedAt) {
		obs := *prev.ObservedAt
		snap.ObservedAt = &obs
	}
	return snap
}

func clampEqualTimestampHealth(prev *sessionHealthEntry, snap contracts.PrinterHealth, now time.Time) (contracts.PrinterHealth, bool) {
	p := prev.health
	snap.Online = snap.Online && p.Online

	switch p.EvaluatedHealth {
	case contracts.EvaluatedHealthFault:
		snap.EvaluatedHealth = contracts.EvaluatedHealthFault
	case contracts.EvaluatedHealthUnverified, "":
		if snap.EvaluatedHealth == contracts.EvaluatedHealthHealthy {
			snap.EvaluatedHealth = p.EvaluatedHealth
		}
	}

	if !p.ExecutionSafe {
		snap.ExecutionSafe = false
		if strings.TrimSpace(snap.ExecutionSafetyReason) == "" {
			snap.ExecutionSafetyReason = p.ExecutionSafetyReason
		}
	}

	snap.PaperJam = snap.PaperJam || p.PaperJam
	snap.CoverOpen = snap.CoverOpen || p.CoverOpen
	snap.OutputBinFull = snap.OutputBinFull || p.OutputBinFull
	if len(snap.BlockingReasons) == 0 && len(p.BlockingReasons) > 0 {
		snap.BlockingReasons = append([]contracts.HealthReason(nil), p.BlockingReasons...)
	}

	if admissionRestrictiveness(p.EffectiveNativeIPPAdmission()) > admissionRestrictiveness(snap.EffectiveNativeIPPAdmission()) {
		snap.NativeIPPAdmission = p.EffectiveNativeIPPAdmission()
	}
	if admissionRestrictiveness(p.EffectiveLocalCUPSAdmission()) > admissionRestrictiveness(snap.EffectiveLocalCUPSAdmission()) {
		snap.LocalCUPSAdmission = p.EffectiveLocalCUPSAdmission()
	}

	// Clamp freshness evidence monotonically so equal-timestamp frames cannot restore freshness.
	if p.EvidenceFreshness == nil {
		snap.EvidenceFreshness = nil
	} else if snap.EvidenceFreshness != nil {
		ef := *snap.EvidenceFreshness
		ef.CUPS = clampEqualTimestampSourceFreshness(p.EvidenceFreshness.CUPS, ef.CUPS)
		ef.NativeIPP = clampEqualTimestampSourceFreshness(p.EvidenceFreshness.NativeIPP, ef.NativeIPP)
		ef.SNMP = clampEqualTimestampSourceFreshness(p.EvidenceFreshness.SNMP, ef.SNMP)
		snap.EvidenceFreshness = &ef
	}

	// Clamp configured and effective physical capacity conservatively.
	if p.ConfiguredTrayCapacity <= 0 || snap.ConfiguredTrayCapacity > p.ConfiguredTrayCapacity {
		snap.ConfiguredTrayCapacity = p.ConfiguredTrayCapacity
	}
	if p.InputTrayCapacityKnown && (!snap.InputTrayCapacityKnown || (p.InputTrayCapacity > 0 && (snap.InputTrayCapacity <= 0 || snap.InputTrayCapacity > p.InputTrayCapacity))) {
		snap.InputTrayCapacityKnown = true
		snap.InputTrayCapacity = p.InputTrayCapacity
	}

	// Preserve authoritative InventorySeq semantics while preventing calibration/stock restoration at same/older seq.
	if snap.InventorySeq <= p.InventorySeq {
		if !p.InventoryCalibrated {
			snap.InventoryCalibrated = false
		}
		if p.EstimatedSheets < snap.EstimatedSheets {
			snap.EstimatedSheets = p.EstimatedSheets
		}
		pTray := strings.ToUpper(strings.TrimSpace(p.PaperTrayStatus))
		if pTray == "UNKNOWN" || pTray == "EMPTY" || pTray == "CHECK_PRINTER" {
			snap.PaperTrayStatus = p.PaperTrayStatus
		}
	}

	prevReady, _ := isHealthEntryReady(prev, now)
	prevAvail := contracts.EvaluateHealthAvailability(p, now, DefaultTelemetryFreshnessWindow).Available
	// An equal-timestamp frame must never restore service availability (e.g. IDLE -> PRINTING
	// while NativeIPPAdmission is NOT_ACCEPTING alongside a sheet-count drop).
	if !prevAvail {
		if p.State == "ERROR" || p.State == "OFFLINE" || p.State == "UNKNOWN" || p.State == "" ||
			(p.State != "PRINTING" && strings.ToUpper(strings.TrimSpace(snap.State)) == "PRINTING") {
			snap.State = p.State
		}
	}

	snapReady, _ := isHealthEntryReady(&sessionHealthEntry{health: snap, receivedAt: prev.receivedAt}, now)
	snapAvail := contracts.EvaluateHealthAvailability(snap, now, DefaultTelemetryFreshnessWindow).Available
	if !prevAvail && snapAvail {
		// Fail closed: never allow an equal-timestamp frame to transition unavailable -> available.
		return snap, false
	}

	prevEffCap := contracts.EffectiveTrayCapacity(p.ConfiguredTrayCapacity, p.InputTrayCapacity, p.InputTrayCapacityKnown)
	snapEffCap := contracts.EffectiveTrayCapacity(snap.ConfiguredTrayCapacity, snap.InputTrayCapacity, snap.InputTrayCapacityKnown)
	prevFresh, _, _ := contracts.ValidateHealthEvidenceFreshness(p, now, DefaultTelemetryFreshnessWindow)
	snapFresh, _, _ := contracts.ValidateHealthEvidenceFreshness(snap, now, DefaultTelemetryFreshnessWindow)

	downgraded := (prevReady && !snapReady) ||
		(prevAvail && !snapAvail) ||
		(prevFresh && !snapFresh) ||
		(p.Online && !snap.Online) ||
		(snap.EvaluatedHealth != p.EvaluatedHealth) ||
		(p.ExecutionSafe && !snap.ExecutionSafe) ||
		(snap.PaperJam && !p.PaperJam) ||
		(snap.CoverOpen && !p.CoverOpen) ||
		(snap.OutputBinFull && !p.OutputBinFull) ||
		(admissionRestrictiveness(snap.EffectiveNativeIPPAdmission()) > admissionRestrictiveness(p.EffectiveNativeIPPAdmission())) ||
		(admissionRestrictiveness(snap.EffectiveLocalCUPSAdmission()) > admissionRestrictiveness(p.EffectiveLocalCUPSAdmission())) ||
		(p.InventoryCalibrated && !snap.InventoryCalibrated) ||
		(snap.EstimatedSheets < p.EstimatedSheets) ||
		(snap.ConfiguredTrayCapacity < p.ConfiguredTrayCapacity) ||
		(snapEffCap < prevEffCap) ||
		(strings.ToUpper(strings.TrimSpace(snap.PaperTrayStatus)) != strings.ToUpper(strings.TrimSpace(p.PaperTrayStatus)))

	return snap, downgraded
}

// EvaluateKioskReadiness returns the canonical connection-bound readiness snapshot and decision
// for a kiosk so WS dispatch admission and HTTP reservation/release share one source of truth.
func (h *Hub) EvaluateKioskReadiness(kioskID string) (connected bool, health contracts.PrinterHealth, hasHealth bool, ready bool, reason string) {
	var pendingInvalidation bool
	connected, health, hasHealth, ready, reason, pendingInvalidation = h.evaluateKioskReadinessAt(kioskID, time.Now().UTC())
	if pendingInvalidation {
		return connected, health, hasHealth, false, "pending unpaid checkout invalidation"
	}
	return connected, health, hasHealth, ready, reason
}

// EvaluateKioskAvailability returns the canonical connection-bound snapshot and customer-service
// availability decision using one snapshot and one evaluation timestamp.
func (h *Hub) EvaluateKioskAvailability(kioskID string) (connected bool, health contracts.PrinterHealth, hasHealth bool, decision contracts.AvailabilityDecision) {
	connected, health, hasHealth, decision, verErr := h.EvaluateKioskAvailabilityContext(context.Background(), kioskID)
	if verErr != nil {
		return connected, health, hasHealth, contracts.AvailabilityDecision{
			Code:   "PRINTER_ERROR",
			Reason: "failed to verify durable maintenance state",
		}
	}
	return connected, health, hasHealth, decision
}

// EvaluateKioskAvailabilityContext evaluates kiosk availability with a cancellation-aware context
// and distinguishes infrastructure verification failures (returned as verificationErr) from
// confirmed kiosk/hardware unavailability decisions.
func (h *Hub) EvaluateKioskAvailabilityContext(ctx context.Context, kioskID string) (connected bool, health contracts.PrinterHealth, hasHealth bool, decision contracts.AvailabilityDecision, verificationErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now().UTC()
	var reason string
	var pendingInvalidation bool
	connected, health, hasHealth, _, reason, pendingInvalidation = h.evaluateKioskReadinessAt(kioskID, now)
	if h.db != nil {
		m, err := h.db.GetKioskMaintenance(ctx, kioskID)
		if err != nil {
			return connected, health, hasHealth, contracts.AvailabilityDecision{}, fmt.Errorf("verify durable maintenance state: %w", err)
		}
		if m != nil {
			h.setKioskMaintenanceMem(kioskID, m.State)
			if m.State != contracts.MaintenanceNone {
				return connected, health, hasHealth, contracts.AvailabilityDecision{
					Code:   "MAINTENANCE_ACTIVE",
					Reason: "kiosk is in preventative maintenance mode",
				}, nil
			}
		}
	}
	if !connected {
		return false, contracts.PrinterHealth{}, false, contracts.AvailabilityDecision{
			Code:   "PRINTER_OFFLINE",
			Reason: firstNonEmpty(reason, "kiosk printer is offline or disconnected"),
		}, nil
	}
	if !hasHealth {
		return true, contracts.PrinterHealth{}, false, contracts.AvailabilityDecision{
			Code:   "TELEMETRY_MISSING",
			Reason: firstNonEmpty(reason, "printer health telemetry is not yet available"),
		}, nil
	}
	if pendingInvalidation {
		return true, health, true, contracts.AvailabilityDecision{
			Code:   "PRINTER_ERROR",
			Reason: "pending unpaid checkout invalidation",
		}, nil
	}
	return true, health, true, contracts.EvaluateHealthAvailability(health, now, DefaultTelemetryFreshnessWindow), nil
}

func (h *Hub) evaluateKioskReadinessAt(kioskID string, now time.Time) (connected bool, health contracts.PrinterHealth, hasHealth bool, ready bool, reason string, pendingInvalidation bool) {
	if h == nil {
		return false, contracts.PrinterHealth{}, false, false, "hub is nil", false
	}

	for attempt := 0; attempt < 2; attempt++ {
		h.mu.RLock()
		sess, ok := h.sessions[kioskID]
		h.mu.RUnlock()
		if !ok || sess == nil || sess.inactive.Load() {
			return false, contracts.PrinterHealth{}, false, false, "kiosk not connected", false
		}

		sess.healthMu.Lock()
		inactive := sess.inactive.Load()
		entry := sess.latestHealth
		calUncertain := sess.pendingRefill != nil
		var copied contracts.PrinterHealth
		var receivedAt time.Time
		hasEntry := entry != nil
		if !inactive && hasEntry {
			copied = cloneHealth(entry.health)
			if calUncertain {
				copied.InventoryCalibrated = false
			}
			receivedAt = entry.receivedAt
		}
		sess.healthMu.Unlock()

		if inactive || !h.isActiveSession(kioskID, sess) {
			continue
		}

		if !hasEntry {
			return true, contracts.PrinterHealth{}, false, false, "no telemetry received on active connection", false
		}
		pendingInvalidation = h.hasPendingInvalidation(kioskID)

		entryCopy := &sessionHealthEntry{health: copied, receivedAt: receivedAt}
		ready, reason = isHealthEntryReady(entryCopy, now)
		if calUncertain && ready {
			ready = false
			reason = "paper inventory calibration is pending"
		}

		if okFresh, _, freshErr := contracts.ValidateHealthEvidenceFreshness(copied, now, DefaultTelemetryFreshnessWindow); now.Sub(receivedAt) > DefaultTelemetryFreshnessWindow || !okFresh {
			copied.Online = false
			if copied.EvaluatedHealth != contracts.EvaluatedHealthFault {
				copied.EvaluatedHealth = contracts.EvaluatedHealthUnverified
			}
			copied.NativeIPPAdmission = contracts.AcceptingJobsUnknown
			copied.LocalCUPSAdmission = contracts.AcceptingJobsUnknown
			if copied.EvidenceFreshness != nil {
				ef := *copied.EvidenceFreshness
				ef.CUPS.Fresh = false
				ef.NativeIPP.Fresh = false
				ef.SNMP.Fresh = false
				copied.EvidenceFreshness = &ef
			}
			if copied.ErrorMessage == "" {
				copied.ErrorMessage = firstNonEmpty(freshErr, "printer health telemetry expired")
			}
		}
		return true, copied, true, ready, reason, pendingInvalidation
	}
	return false, contracts.PrinterHealth{}, false, false, "kiosk not connected", false
}

// IsKioskReadyForDispatch returns true iff the kiosk has an active session whose latest valid
// telemetry is fresh within 6s (both observation and server receipt), HEALTHY, and ExecutionSafe.
// It is not blocked solely by pending unpaid-checkout invalidation.
func (h *Hub) IsKioskReadyForDispatch(kioskID string) (bool, string) {
	_, _, _, ready, reason, _ := h.evaluateKioskReadinessAt(kioskID, time.Now().UTC())
	return ready, reason
}

// SendJob dispatches a PrintJobCommand envelope ONLY when the kiosk is connected and currently
// passes connection-bound canonical readiness and execution-safety gating.
func (h *Hub) SendJob(ctx context.Context, cmd contracts.PrintJobCommand) error {
	if h == nil {
		return fmt.Errorf("send job: hub is nil")
	}
	if ctx == nil {
		return fmt.Errorf("send job: context is nil")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("send job: %w", err)
	}

	h.mu.RLock()
	sess, ok := h.sessions[cmd.KioskID]
	h.mu.RUnlock()
	if !ok || sess == nil {
		return fmt.Errorf("send job: kiosk %q not connected", cmd.KioskID)
	}
	return h.sendJobToSession(ctx, sess, cmd)
}

func (h *Hub) sendJobToSession(ctx context.Context, sess *kioskSession, cmd contracts.PrintJobCommand) error {
	return h.sendJobToSessionWithAuth(ctx, sess, cmd, true)
}

func (h *Hub) sendJobToSessionWithAuth(ctx context.Context, sess *kioskSession, cmd contracts.PrintJobCommand, markSent bool) error {
	if sess == nil {
		return fmt.Errorf("send job: kiosk %q not connected", cmd.KioskID)
	}
	if strings.TrimSpace(cmd.JobID) == "" {
		return fmt.Errorf("send job: empty job ID")
	}
	if strings.TrimSpace(cmd.KioskID) == "" {
		return fmt.Errorf("send job: empty kiosk ID")
	}
	if strings.TrimSpace(cmd.DownloadURL) == "" {
		return fmt.Errorf("send job: empty download URL")
	}
	if cmd.TotalPages < 1 {
		return fmt.Errorf("send job: total pages must be >= 1")
	}
	if cmd.TotalSheets < 1 {
		return fmt.Errorf("send job: total sheets must be >= 1")
	}
	if cmd.Copies < 1 {
		return fmt.Errorf("send job: copies must be >= 1")
	}
	if !isValidDuplex(cmd.Duplex) {
		return fmt.Errorf("send job: invalid duplex mode %q", cmd.Duplex)
	}
	if err := contracts.ValidatePrintModeAgainstPolicy(cmd.Duplex, cmd.ColorMode, h.productPolicy()); err != nil {
		return fmt.Errorf("send job: %w", err)
	}
	if cmd.StartFromPage < 1 || cmd.StartFromPage > cmd.TotalPages {
		return fmt.Errorf("send job: invalid start from page %d", cmd.StartFromPage)
	}

	msg := wireMessage{
		Type: "job",
		Job:  &cmd,
	}

	writeToSession := func() error {
		sess.sendMu.Lock()
		defer sess.sendMu.Unlock()
		if !h.isActiveSession(cmd.KioskID, sess) {
			return fmt.Errorf("send job: session for kiosk %q is no longer active", cmd.KioskID)
		}
		if ready, reason := h.isSessionReadyForDispatch(sess, time.Now().UTC()); !ready {
			sess.reconcileRetryNeeded.Store(true)
			return fmt.Errorf("send job: kiosk %q not ready (%s)", cmd.KioskID, reason)
		}
		if err := wsjson.Write(ctx, sess.conn, msg); err != nil {
			sess.reconcileRetryNeeded.Store(true)
			return fmt.Errorf("send job: write to kiosk %q: %w", cmd.KioskID, err)
		}
		return nil
	}

	if h.db != nil {
		orderID := strings.TrimSpace(cmd.OrderID)
		if orderID == "" {
			orderID = cmd.JobID
		}
		return h.db.AuthorizeAndMarkDispatchSent(ctx, orderID, cmd.JobID, cmd.KioskID, markSent, writeToSession)
	}

	return writeToSession()
}

// MarkDispatchRetryNeeded flags the currently active kiosk session so its next verified healthy
// telemetry frame retries any still-PENDING authorized dispatch intents without requiring reconnect.
func (h *Hub) MarkDispatchRetryNeeded(kioskID string) {
	if h == nil {
		return
	}
	h.mu.RLock()
	sess, ok := h.sessions[kioskID]
	h.mu.RUnlock()
	if !ok || sess == nil || sess.inactive.Load() {
		return
	}
	sess.reconcileRetryNeeded.Store(true)
}

// IsConnected returns whether the specified kiosk currently has an active WebSocket session.
func (h *Hub) IsConnected(kioskID string) bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	sess, ok := h.sessions[kioskID]
	return ok && sess != nil
}

// LatestHealth returns the connection-bound printer health observation for an active kiosk session.
// If the kiosk is disconnected or no telemetry has arrived on this session, ok is false.
// If stored telemetry is older than 6s (observation or server receipt), EvaluatedHealth is expired to UNVERIFIED.
func (h *Hub) LatestHealth(kioskID string) (contracts.PrinterHealth, bool) {
	connected, copied, hasHealth, _, _ := h.EvaluateKioskReadiness(kioskID)
	if !connected || !hasHealth {
		return contracts.PrinterHealth{}, false
	}
	return copied, true
}

func cloneHealth(h contracts.PrinterHealth) contracts.PrinterHealth {
	cp := h
	if len(h.BlockingReasons) > 0 {
		cp.BlockingReasons = append([]contracts.HealthReason(nil), h.BlockingReasons...)
	}
	if len(h.Warnings) > 0 {
		cp.Warnings = append([]contracts.HealthReason(nil), h.Warnings...)
	}
	if h.EvidenceFreshness != nil {
		ef := *h.EvidenceFreshness
		cp.EvidenceFreshness = &ef
	}
	return cp
}

func firstNonEmpty(a, b string) string {
	if t := strings.TrimSpace(a); t != "" {
		return t
	}
	return strings.TrimSpace(b)
}

func isValidHealthState(state string) bool {
	switch state {
	case "IDLE", "PRINTING", "WARMING_UP", "ERROR", "OFFLINE", "UNKNOWN":
		return true
	default:
		return false
	}
}

func isValidEvaluatedHealth(status contracts.EvaluatedHealthStatus) bool {
	switch status {
	case contracts.EvaluatedHealthHealthy, contracts.EvaluatedHealthFault, contracts.EvaluatedHealthUnverified:
		return true
	default:
		return false
	}
}

func isValidTrayState(tray string) bool {
	switch tray {
	case "OK", "LOW", "EMPTY", "UNKNOWN", "CHECK_PRINTER":
		return true
	default:
		return false
	}
}

func isValidDuplex(d contracts.DuplexMode) bool {
	switch d {
	case contracts.DuplexSimplex, contracts.DuplexLongEdge, contracts.DuplexShortEdge:
		return true
	default:
		return false
	}
}

func isValidJobStatus(s contracts.JobStatus) bool {
	switch s {
	case contracts.JobStatusUploaded,
		contracts.JobStatusNormalized,
		contracts.JobStatusPendingPayment,
		contracts.JobStatusPaidWaiting,
		contracts.JobStatusDispatched,
		contracts.JobStatusSpooling,
		contracts.JobStatusPrinting,
		contracts.JobStatusCompleted,
		contracts.JobStatusPausedError,
		contracts.JobStatusFailedRefundable:
		return true
	default:
		return false
	}
}

// BroadcastSyncAds broadcasts the authoritative active ads to all currently connected kiosks in real time.
// When a store is attached, it reads the latest active manifest under adSyncMu and never falls back to stale caller snapshots.
func (h *Hub) BroadcastSyncAds(ctx context.Context, ads []contracts.AdItem) {
	if ctx == nil {
		ctx = context.Background()
	}
	h.adSyncMu.Lock()
	defer h.adSyncMu.Unlock()

	effectiveAds := ads
	if h.db != nil {
		dbCtx, dbCancel := context.WithTimeout(ctx, 2*time.Second)
		latestAds, err := h.db.GetActiveAds(dbCtx)
		dbCancel()
		if err != nil {
			log.Printf("[HUB] BroadcastSyncAds skipped: failed to read authoritative active ads: %v", err)
			return
		}
		effectiveAds = latestAds
	}

	h.mu.RLock()
	sessions := make([]*kioskSession, 0, len(h.sessions))
	for _, sess := range h.sessions {
		sessions = append(sessions, sess)
	}
	h.mu.RUnlock()

	msg := wireMessage{Type: "sync_ads", Ads: effectiveAds}
	for _, sess := range sessions {
		if !tryLockMutex(ctx, &sess.sendMu, 200*time.Millisecond) {
			log.Printf("[HUB] BroadcastSyncAds skipped slow session %q: send lock busy", sess.kioskID)
			continue
		}
		writeCtx, writeCancel := context.WithTimeout(ctx, 2*time.Second)
		_ = wsjson.Write(writeCtx, sess.conn, msg)
		sess.sendMu.Unlock()
		writeCancel()
	}
}

func tryLockMutex(ctx context.Context, mu *sync.Mutex, timeout time.Duration) bool {
	if mu.TryLock() {
		return true
	}
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if mu.TryLock() {
				return true
			}
		}
	}
	return false
}

func (h *Hub) validateProgressInventoryLocked(sess *kioskSession, inv *contracts.InventorySnapshot) error {
	if inv == nil {
		return errors.New("missing required inventory snapshot")
	}
	if inv.EstimatedSheets < 0 {
		return fmt.Errorf("negative estimated_sheets %d", inv.EstimatedSheets)
	}
	if inv.InventoryCalibrated && sess != nil && sess.latestHealth != nil && sess.latestHealth.health.ConfiguredTrayCapacity > 0 {
		if inv.EstimatedSheets > sess.latestHealth.health.ConfiguredTrayCapacity {
			return fmt.Errorf("estimated_sheets %d exceeds configured tray capacity %d", inv.EstimatedSheets, sess.latestHealth.health.ConfiguredTrayCapacity)
		}
	}
	return nil
}

func (h *Hub) validateProgressInventory(sess *kioskSession, inv *contracts.InventorySnapshot) error {
	if sess == nil {
		return h.validateProgressInventoryLocked(nil, inv)
	}
	sess.healthMu.Lock()
	defer sess.healthMu.Unlock()
	return h.validateProgressInventoryLocked(sess, inv)
}

// reconcileSessionInventoryLocked is the single canonical inventory reconciliation mechanism across
// health telemetry, progress/job_ack snapshots, and correlated refill acknowledgements.
// Caller must hold sess.healthMu.
func (h *Hub) reconcileSessionInventoryLocked(sess *kioskSession, incoming contracts.InventorySnapshot) {
	if sess == nil {
		return
	}
	if !sess.hasInventory {
		sess.hasInventory = true
		sess.inventory = incoming
	} else if incoming.InventorySeq > sess.inventory.InventorySeq {
		sess.inventory = incoming
	} else if incoming.InventorySeq == sess.inventory.InventorySeq {
		if incoming.EstimatedSheets < sess.inventory.EstimatedSheets {
			sess.inventory.EstimatedSheets = incoming.EstimatedSheets
		}
		if !incoming.InventoryCalibrated {
			sess.inventory.InventoryCalibrated = false
		}
	}

	if sess.latestHealth == nil {
		// Never create synthetic readiness or renew freshness before initial verified hardware health arrives.
		return
	}
	cur := &sess.latestHealth.health
	cur.EstimatedSheets = sess.inventory.EstimatedSheets
	cur.InventoryCalibrated = sess.inventory.InventoryCalibrated
	cur.InventorySeq = sess.inventory.InventorySeq
	if !sess.inventory.InventoryCalibrated && strings.ToUpper(strings.TrimSpace(cur.PaperTrayStatus)) != "EMPTY" {
		cur.PaperTrayStatus = "UNKNOWN"
	}
}

func (h *Hub) applySessionInventorySnapshot(sess *kioskSession, inv *contracts.InventorySnapshot) error {
	if sess == nil {
		return errors.New("kiosk session is nil")
	}
	sess.healthMu.Lock()
	defer sess.healthMu.Unlock()
	if sess.inactive.Load() {
		return errors.New("kiosk session is inactive")
	}
	if err := h.validateProgressInventoryLocked(sess, inv); err != nil {
		return err
	}
	h.reconcileSessionInventoryLocked(sess, *inv)
	return nil
}

func (h *Hub) handleRefillAck(kioskID string, sess *kioskSession, msg wireMessage) {
	if sess == nil || strings.TrimSpace(msg.RequestID) == "" || !h.isActiveSession(kioskID, sess) {
		return
	}

	sess.healthMu.Lock()
	op := sess.pendingRefill
	if op == nil || op.reqID != msg.RequestID || sess.inactive.Load() {
		sess.healthMu.Unlock()
		return
	}

	notify := func(err error) {
		if op.ch != nil {
			select {
			case op.ch <- err:
			default:
			}
		}
	}

	if !msg.OK {
		sess.pendingRefill = nil
		availOK := h.resyncSessionExpiryLocked(kioskID, sess, time.Now().UTC())
		sess.healthMu.Unlock()
		if !availOK {
			h.triggerUnpaidInvalidation(kioskID)
		}
		errMsg := firstNonEmpty(msg.Error, "kiosk rejected refill calibration")
		notify(errors.New(errMsg))
		return
	}
	if !msg.Calibrated || msg.Sheets == nil || *msg.Sheets != op.requestedSheets || msg.InventorySeq == 0 || msg.InventorySeq <= op.initialSeq {
		var ambErr error
		if !msg.Calibrated {
			ambErr = errors.New("kiosk did not confirm durable calibration flag")
		} else if msg.Sheets == nil || *msg.Sheets != op.requestedSheets {
			got := 0
			if msg.Sheets != nil {
				got = *msg.Sheets
			}
			ambErr = fmt.Errorf("returned sheet count %d does not match requested count %d", got, op.requestedSheets)
		} else {
			ambErr = fmt.Errorf("refill acknowledgement sequence %d did not advance past initial sequence %d", msg.InventorySeq, op.initialSeq)
		}
		sess.healthMu.Unlock()
		h.invalidateSessionOnAmbiguousRefill(kioskID, sess, "ambiguous refill acknowledgement")
		notify(ambErr)
		return
	}

	// Validated calibration outcome: resolve pending operation and reconcile inventory canonically.
	// Never renew observation or receipt timestamps through calibration.
	sess.pendingRefill = nil
	h.reconcileSessionInventoryLocked(sess, contracts.InventorySnapshot{
		EstimatedSheets:     *msg.Sheets,
		InventoryCalibrated: true,
		InventorySeq:        msg.InventorySeq,
	})
	availOK := h.resyncSessionExpiryLocked(kioskID, sess, time.Now().UTC())
	sess.healthMu.Unlock()
	if !availOK {
		h.triggerUnpaidInvalidation(kioskID)
	} else {
		h.retryPendingInvalidationIfIdle(kioskID)
	}
	if h.db != nil {
		if m, err := h.db.GetKioskMaintenance(context.Background(), kioskID); err == nil && m != nil && m.State == contracts.MaintenanceActive {
			_ = h.db.UpdateMaintenanceCalibratedSeq(context.Background(), kioskID, m.SessionID, msg.InventorySeq)
		}
	}
	notify(nil)
}

func (h *Hub) invalidateSessionOnAmbiguousRefill(kioskID string, sess *kioskSession, reason string) {
	if h == nil || sess == nil {
		return
	}
	var wasActive bool
	h.mu.Lock()
	sess.inactive.Store(true)
	if h.sessions[kioskID] == sess {
		delete(h.sessions, kioskID)
		wasActive = true
	}
	h.mu.Unlock()

	sess.healthMu.Lock()
	sess.pendingRefill = nil
	sess.latestHealth = nil
	sess.expiryTimerGen++
	if sess.expiryTimer != nil {
		sess.expiryTimer.Stop()
		sess.expiryTimer = nil
	}
	sess.healthMu.Unlock()

	if sess.conn != nil {
		_ = sess.conn.Close(websocket.StatusGoingAway, reason)
	}
	if wasActive {
		h.triggerUnpaidInvalidation(kioskID)
	}
}

// SendRefill sends an authenticated operator paper refill command to the connected kiosk
// and waits for confirmed durable application from the Pi.
func (h *Hub) SendRefill(ctx context.Context, kioskID string, sheets int) error {
	return h.SendRefillForMaintenance(ctx, kioskID, sheets, "")
}

// SendRefillForMaintenance sends an authenticated refill command optionally bound to an active maintenance session.
func (h *Hub) SendRefillForMaintenance(ctx context.Context, kioskID string, sheets int, maintSessionID string) error {
	if h == nil {
		return errors.New("hub is nil")
	}
	if ctx == nil {
		return errors.New("context is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if sheets < 0 {
		return fmt.Errorf("sheets must be non-negative, got %d", sheets)
	}
	h.mu.RLock()
	sess, ok := h.sessions[kioskID]
	h.mu.RUnlock()
	if !ok || sess == nil || !h.isActiveSession(kioskID, sess) {
		return errors.New("kiosk not connected")
	}

	reqID := fmt.Sprintf("refill-%d-%d", time.Now().UnixNano(), h.refillSeq.Add(1))
	ackCh := make(chan error, 1)

	s := sheets
	msg := wireMessage{
		Type:                 "refill",
		Sheets:               &s,
		RequestID:            reqID,
		MaintenanceSessionID: strings.TrimSpace(maintSessionID),
	}

	// Lock order: reserveMu -> sess.sendMu -> h.mu/sess.healthMu.
	// Holding sendMu across pendingRefill establishment and refill write serializes against
	// sendJobToSessionWithAuth's final readiness check and job write.
	unlockReserve := h.LockKioskReservation(kioskID)
	if h.db != nil {
		curMaint, mErr := h.db.GetKioskMaintenance(ctx, kioskID)
		if mErr != nil {
			unlockReserve()
			return fmt.Errorf("failed to verify maintenance state before calibration: %w", mErr)
		}
		reqSess := strings.TrimSpace(maintSessionID)
		switch curMaint.State {
		case contracts.MaintenanceStarting,
			contracts.MaintenanceEnding,
			contracts.MaintenanceReleasePending,
			contracts.MaintenanceStartUncertain,
			contracts.MaintenanceEndUncertain:
			unlockReserve()
			return fmt.Errorf("%w: cannot calibrate while maintenance transition is %s", store.ErrMaintenanceConflict, curMaint.State)
		case contracts.MaintenanceActive:
			if reqSess == "" || reqSess != curMaint.SessionID {
				unlockReserve()
				return fmt.Errorf("%w: exact maintenance session_id is required for calibration during active maintenance", store.ErrMaintenanceConflict)
			}
		case "", contracts.MaintenanceNone:
			if reqSess != "" {
				unlockReserve()
				return fmt.Errorf("%w: maintenance is not active for session %q", store.ErrMaintenanceConflict, reqSess)
			}
		default:
			unlockReserve()
			return fmt.Errorf("%w: unrecognized maintenance state %q", store.ErrMaintenanceConflict, curMaint.State)
		}
	}
	sess.sendMu.Lock()
	sess.healthMu.Lock()
	if !h.isActiveSession(kioskID, sess) {
		sess.healthMu.Unlock()
		sess.sendMu.Unlock()
		unlockReserve()
		return errors.New("kiosk not connected")
	}
	if sess.pendingRefill != nil {
		sess.healthMu.Unlock()
		sess.sendMu.Unlock()
		unlockReserve()
		return errors.New("previous refill calibration is still unresolved; cannot start another calibration")
	}
	sess.pendingRefill = &pendingRefillOp{
		reqID:           reqID,
		requestedSheets: sheets,
		initialSeq:      sess.inventory.InventorySeq,
		ch:              ackCh,
	}
	sess.expiryTimerGen++
	if sess.expiryTimer != nil {
		sess.expiryTimer.Stop()
		sess.expiryTimer = nil
	}
	sess.healthMu.Unlock()
	writeErr := wsjson.Write(ctx, sess.conn, msg)
	sess.sendMu.Unlock()
	unlockReserve()

	// Unresolved calibration makes kiosk unavailable; invalidate any active unpaid checkouts.
	h.triggerUnpaidInvalidation(kioskID)

	if writeErr != nil {
		h.invalidateSessionOnAmbiguousRefill(kioskID, sess, "refill transmission failed")
		return fmt.Errorf("failed to transmit refill command: %w", writeErr)
	}

	select {
	case opErr := <-ackCh:
		if !h.isActiveSession(kioskID, sess) {
			return errors.New("kiosk session replaced or disconnected before confirming refill calibration")
		}
		return opErr
	case <-sess.closed:
		return errors.New("kiosk session replaced or disconnected before confirming refill calibration")
	case <-ctx.Done():
		h.invalidateSessionOnAmbiguousRefill(kioskID, sess, "refill confirmation timed out")
		return fmt.Errorf("timed out waiting for kiosk refill confirmation: %w", ctx.Err())
	}
}

// ConnectedKiosksCount returns the number of currently connected kiosks.
func (h *Hub) ConnectedKiosksCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.sessions)
}

// resyncSessionExpiryLocked stops any previous expiry timer, advances expiryTimerGen,
// and schedules a new expiry timer at the earliest authoritative expiry when cached
// evidence is currently valid and no calibration is pending. Caller must hold sess.healthMu.
func (h *Hub) resyncSessionExpiryLocked(kioskID string, sess *kioskSession, now time.Time) bool {
	sess.expiryTimerGen++
	if sess.expiryTimer != nil {
		sess.expiryTimer.Stop()
		sess.expiryTimer = nil
	}
	if sess.latestHealth == nil || sess.inactive.Load() {
		return false
	}
	snapshot := sess.latestHealth.health
	recvAt := sess.latestHealth.receivedAt
	availOK, _ := contracts.IsHealthAvailable(snapshot, now, DefaultTelemetryFreshnessWindow)
	if !availOK || now.Sub(recvAt) > DefaultTelemetryFreshnessWindow {
		return false
	}
	if sess.pendingRefill != nil {
		return true
	}

	// Schedule invalidation at the earliest authoritative expiry across hardware observations,
	// UpdatedAt, and server receipt freshness without restarting the full window.
	earliestExpiry := recvAt.Add(DefaultTelemetryFreshnessWindow)
	if _, oldestObs, _ := contracts.ValidateHealthEvidenceFreshness(snapshot, now, DefaultTelemetryFreshnessWindow); !oldestObs.IsZero() {
		if obsExp := oldestObs.Add(DefaultTelemetryFreshnessWindow); obsExp.Before(earliestExpiry) {
			earliestExpiry = obsExp
		}
	}
	if !snapshot.UpdatedAt.IsZero() {
		if updExp := snapshot.UpdatedAt.Add(DefaultTelemetryFreshnessWindow); updExp.Before(earliestExpiry) {
			earliestExpiry = updExp
		}
	}
	delay := earliestExpiry.Sub(now) + 10*time.Millisecond
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	timerGen := sess.expiryTimerGen
	sess.expiryTimer = time.AfterFunc(delay, func() {
		h.onSessionTelemetryExpired(kioskID, sess, timerGen)
	})
	return true
}

func (h *Hub) hasPendingInvalidation(kioskID string) bool {
	if h == nil {
		return false
	}
	h.invalidationMu.Lock()
	st := h.invalidations[kioskID]
	pending := st != nil && st.pendingGen != 0
	h.invalidationMu.Unlock()
	return pending
}

func (h *Hub) bumpInvalidationLocked(kioskID string) uint64 {
	if h.invalidations == nil {
		h.invalidations = make(map[string]*invalidationState)
	}
	st := h.invalidations[kioskID]
	if st == nil {
		st = &invalidationState{}
		h.invalidations[kioskID] = st
	}
	if st.retryTimer != nil {
		st.retryTimer.Stop()
		st.retryTimer = nil
	}
	st.nextGen++
	st.pendingGen = st.nextGen
	return st.pendingGen
}

func (h *Hub) isCurrentInvalidationGen(kioskID string, gen uint64) bool {
	if h == nil || gen == 0 {
		return false
	}
	h.invalidationMu.Lock()
	st := h.invalidations[kioskID]
	current := st != nil && st.pendingGen == gen
	h.invalidationMu.Unlock()
	return current
}

func (h *Hub) triggerUnpaidInvalidation(kioskID string) {
	if h == nil || strings.TrimSpace(kioskID) == "" || h.db == nil {
		return
	}
	h.invalidationMu.Lock()
	gen := h.bumpInvalidationLocked(kioskID)
	h.invalidationMu.Unlock()

	h.runUnpaidInvalidation(kioskID, gen, 0)
}

func (h *Hub) runUnpaidInvalidation(kioskID string, gen uint64, attempt int) {
	if h == nil || h.db == nil || h.closed.Load() {
		return
	}
	if !h.isCurrentInvalidationGen(kioskID, gen) {
		return
	}

	unlock := h.LockKioskReservation(kioskID)
	h.runUnpaidInvalidationWithLock(kioskID, gen, attempt, unlock)
}

func (h *Hub) runUnpaidInvalidationWithLock(kioskID string, gen uint64, attempt int, unlock func()) {
	// Revalidate invalidation operation identity after acquiring the per-kiosk reservation lock,
	// immediately before performing database cancellation.
	if !h.isCurrentInvalidationGen(kioskID, gen) {
		unlock()
		return
	}

	h.invalidationMu.Lock()
	if st := h.invalidations[kioskID]; st != nil && st.pendingGen == gen {
		st.inFlight = true
		st.lastAttemptAt = time.Now()
		st.retryTimer = nil
	}
	h.invalidationMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err := h.db.CancelActiveUnpaidSessionsForKiosk(ctx, kioskID, time.Now().UTC())
	cancel()
	unlock()

	h.invalidationMu.Lock()
	defer h.invalidationMu.Unlock()
	st := h.invalidations[kioskID]
	if st == nil || st.pendingGen != gen {
		if st != nil {
			st.inFlight = false
		}
		return
	}
	st.inFlight = false
	if err == nil {
		st.pendingGen = 0
		if st.retryTimer != nil {
			st.retryTimer.Stop()
			st.retryTimer = nil
		}
		return
	}
	log.Printf("[HUB] Failed canceling unpaid sessions for unavailable kiosk %q (attempt %d/%d): %v", kioskID, attempt+1, maxInvalidationRetries, err)
	if h.closed.Load() || attempt+1 >= maxInvalidationRetries || strings.Contains(err.Error(), "database is closed") {
		return
	}
	st.retryTimer = time.AfterFunc(150*time.Millisecond, func() {
		h.runUnpaidInvalidation(kioskID, gen, attempt+1)
	})
}

// retryPendingInvalidationIfIdle re-triggers one bounded retry of an existing pending
// invalidation operation (e.g. after a prolonged database outage exhausted the initial retry
// budget) when a subsequent kiosk lifecycle event arrives.
func (h *Hub) retryPendingInvalidationIfIdle(kioskID string) {
	if h == nil || h.db == nil || h.closed.Load() {
		return
	}
	h.invalidationMu.Lock()
	st := h.invalidations[kioskID]
	if st == nil || st.pendingGen == 0 || st.inFlight || st.retryTimer != nil {
		h.invalidationMu.Unlock()
		return
	}
	if !st.lastAttemptAt.IsZero() && time.Since(st.lastAttemptAt) < 150*time.Millisecond {
		h.invalidationMu.Unlock()
		return
	}
	gen := st.pendingGen
	st.inFlight = true
	st.lastAttemptAt = time.Now()
	h.invalidationMu.Unlock()

	go h.runUnpaidInvalidation(kioskID, gen, 0)
}

func (h *Hub) onSessionTelemetryExpired(kioskID string, sess *kioskSession, timerGen uint64) {
	if h == nil || h.db == nil || h.closed.Load() {
		return
	}
	unlock := h.LockKioskReservation(kioskID)
	if !h.isActiveSession(kioskID, sess) {
		unlock()
		return
	}
	sess.healthMu.Lock()
	staleTimer := sess.inactive.Load() || sess.expiryTimerGen != timerGen
	sess.healthMu.Unlock()
	if staleTimer {
		unlock()
		return
	}
	if _, _, _, ready, _ := h.EvaluateKioskReadiness(kioskID); ready {
		unlock()
		return
	}
	h.invalidationMu.Lock()
	gen := h.bumpInvalidationLocked(kioskID)
	h.invalidationMu.Unlock()
	h.runUnpaidInvalidationWithLock(kioskID, gen, 0, unlock)
}
