(function () {
  "use strict";

  const POLL_INTERVAL_MS = 3000;

  function statusBadgeClass(category) {
    switch (String(category || "").toUpperCase()) {
      case "READY":
        return "badge badge-ready";
      case "MAINTENANCE":
        return "badge badge-maintenance";
      case "FAULT":
        return "badge badge-fault";
      case "STALE":
        return "badge badge-stale";
      default:
        return "badge badge-offline";
    }
  }

  function validateExactRefillInput(rawValue, effectiveCapacity) {
    const trimmed = String(rawValue ?? "").trim();
    if (!trimmed || !/^\d+$/.test(trimmed)) {
      return { valid: false, error: "Enter a whole non-negative sheet count." };
    }
    const sheets = Number(trimmed);
    if (!Number.isSafeInteger(sheets) || sheets < 0) {
      return { valid: false, error: "Sheet count must be zero or greater." };
    }
    if (!Number.isFinite(effectiveCapacity) || effectiveCapacity <= 0) {
      return { valid: false, error: "Effective tray capacity is unavailable." };
    }
    if (sheets > effectiveCapacity) {
      return {
        valid: false,
        error: `Sheet count (${sheets}) exceeds effective tray capacity (${effectiveCapacity}).`,
      };
    }
    return { valid: true, sheets };
  }

  function computeActionState(kiosk, inFlight, verified) {
    const available = verified && kiosk?.connected === true && kiosk?.telemetry_fresh === true;
    const busy = Boolean(inFlight) || !available;
    const el = (kiosk && kiosk.eligibility) || {};
    return {
      canStart: !busy && Boolean(el.can_start_maintenance),
      canEnd: !busy && Boolean(el.can_end_maintenance),
      canRefill: !busy && Boolean(el.can_refill),
      startReason: el.start_reason || "",
      endReason: el.end_reason || "",
      refillReason: el.refill_reason || "",
    };
  }

  function formatInventorySummary(kiosk) {
    if (!kiosk) return "-";
    const cap = kiosk.effective_capacity || kiosk.configured_tray_capacity || 0;
    const cal = kiosk.inventory_calibrated ? "Calibrated" : "Uncalibrated";
    return `${kiosk.estimated_sheets} / ${cap} (${cal}, seq ${kiosk.inventory_seq || 0})`;
  }

  function createKioskRefresh({ read, onStart, onSuccess, onFailure }) {
    let inFlight;
    let revision = 0;
    async function refresh() {
      if (inFlight) return inFlight;
      const request = ++revision;
      onStart();
      inFlight = (async () => {
        try {
          const kiosks = await read();
          if (!Array.isArray(kiosks)) throw new Error('Kiosk state response was incomplete.');
          if (request !== revision) return false;
          onSuccess(kiosks);
          return true;
        } catch (err) {
          if (request === revision) onFailure(err);
          return false;
        }
      })();
      try { return await inFlight; }
      finally { inFlight = null; }
    }
    return {
      refresh,
      invalidate() { revision++; },
      async afterMutation() {
        if (inFlight) await inFlight;
        return refresh();
      }
    };
  }

  const exported = {
    statusBadgeClass,
    validateExactRefillInput,
    computeActionState,
    createKioskRefresh,
    formatInventorySummary,
  };
  if (typeof module !== "undefined" && module.exports) {
    module.exports = exported;
  }
  if (typeof window === "undefined" || typeof document === "undefined") {
    return;
  }

  const state = {
    user: null,
    kiosks: [],
    selectedKioskID: null,
    inFlightMutation: false,
    kioskState: "unavailable",
    pollTimer: null,
  };

  const els = {
    loader: document.getElementById("app-loader"),
    serviceView: document.getElementById("service-unavailable-view"),
    serviceMsg: document.getElementById("service-unavailable-msg"),
    serviceRetryBtn: document.getElementById("service-retry-btn"),
    portalView: document.getElementById("portal-view"),
    staffRole: document.getElementById("staff-role-badge"),
    staffUser: document.getElementById("staff-username"),
    adminLink: document.getElementById("admin-link"),
    logoutBtn: document.getElementById("logout-btn"),
    refreshBtn: document.getElementById("refresh-btn"),
    openPwBtn: document.getElementById("open-password-btn"),
    closePwBtn: document.getElementById("close-password-btn"),
    pwSection: document.getElementById("password-section"),
    pwForm: document.getElementById("password-form"),
    pwCur: document.getElementById("cur-password"),
    pwNew: document.getElementById("new-password"),
    pwFeedback: document.getElementById("password-feedback"),
    pwSubmit: document.getElementById("password-submit"),
    globalBanner: document.getElementById("global-banner"),
    kioskList: document.getElementById("kiosk-list"),
    detailSection: document.getElementById("detail-section"),
    detailTitle: document.getElementById("detail-title"),
    detailSubtitle: document.getElementById("detail-subtitle"),
    detailBadge: document.getElementById("detail-status-badge"),
    detailGuidance: document.getElementById("detail-guidance"),
    detailMaintBanner: document.getElementById("detail-maint-banner"),
    detailFeedback: document.getElementById("detail-action-feedback"),
    mConn: document.getElementById("m-connectivity"),
    mInv: document.getElementById("m-inventory"),
    mTray: document.getElementById("m-tray"),
    mMaint: document.getElementById("m-maint"),
    startReason: document.getElementById("start-reason"),
    startBtn: document.getElementById("start-maint-btn"),
    refillReason: document.getElementById("refill-reason"),
    refillCap: document.getElementById("refill-cap"),
    refillForm: document.getElementById("refill-form"),
    refillSheets: document.getElementById("refill-sheets"),
    refillBtn: document.getElementById("refill-btn"),
    endReason: document.getElementById("end-reason"),
    endBtn: document.getElementById("end-maint-btn"),
    modal: document.getElementById("confirm-modal"),
    confirmTitle: document.getElementById("confirm-title"),
    confirmBody: document.getElementById("confirm-body"),
    confirmCancel: document.getElementById("confirm-cancel"),
    confirmOk: document.getElementById("confirm-ok"),
  };

  async function apiFetch(url, opts) {
    const ctrl = (typeof AbortController === "function" && !(opts && opts.signal)) ? new AbortController() : null;
    let timedOut = false;
    const timer = ctrl ? setTimeout(() => {
      timedOut = true;
      ctrl.abort();
    }, 10000) : null;
    const signal = (opts && opts.signal) || (ctrl ? ctrl.signal : undefined);

    try {
      const res = await fetch(url, Object.assign({
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        signal,
      }, opts || {}));

      const data = await new Promise((resolve, reject) => {
        let onAbort;
        if (signal) {
          if (signal.aborted) {
            const abortErr = new Error("Aborted");
            abortErr.name = "AbortError";
            reject(abortErr);
            return;
          }
          onAbort = () => {
            const abortErr = new Error("Aborted");
            abortErr.name = "AbortError";
            reject(abortErr);
          };
          signal.addEventListener("abort", onAbort, { once: true });
        }
        res.text().then((txt) => {
          if (onAbort && signal) signal.removeEventListener("abort", onAbort);
          try {
            resolve(txt && txt.trim() ? JSON.parse(txt) : {});
          } catch (_) {
            resolve({});
          }
        }).catch((err) => {
          if (onAbort && signal) signal.removeEventListener("abort", onAbort);
          reject(err);
        });
      });

      if (!res.ok) {
        if (res.status === 401 && url !== "/api/staff/password" && window.XeroxGoStaffSession) {
          window.XeroxGoStaffSession.handleWorkspaceSessionExpired({
            targetRoute: "/attendant",
            onBeforeRedirect: () => {
              state.user = null;
              stopPolling();
            },
            navigateFn: (u) => window.location.replace(u),
          });
        }
        const err = new Error(data.error || `Request failed (${res.status})`);
        err.status = res.status;
        throw err;
      }
      return data;
    } catch (err) {
      if (timedOut || (err && err.name === "AbortError")) {
        const tErr = new Error("Request timed out. Please try again.");
        tErr.status = 0;
        throw tErr;
      }
      throw err;
    } finally {
      if (timer !== null) clearTimeout(timer);
    }
  }

  function showBanner(el, msg, kind) {
    if (!el) return;
    if (!msg) {
      el.classList.add("hidden");
      el.textContent = "";
      return;
    }
    el.className = `alert alert-${kind || "info"}`;
    el.textContent = msg;
    el.classList.remove("hidden");
  }

  function confirmDialog(title, body) {
    return new Promise((resolve) => {
      els.confirmTitle.textContent = title;
      els.confirmBody.textContent = body;
      els.modal.classList.remove("hidden");
      const cleanup = (ok) => {
        els.modal.classList.add("hidden");
        els.confirmOk.removeEventListener("click", onOk);
        els.confirmCancel.removeEventListener("click", onCancel);
        resolve(ok);
      };
      const onOk = () => cleanup(true);
      const onCancel = () => cleanup(false);
      els.confirmOk.addEventListener("click", onOk);
      els.confirmCancel.addEventListener("click", onCancel);
    });
  }

  function renderKioskList() {
    els.kioskList.innerHTML = "";
    if (!state.kiosks.length) {
      const empty = document.createElement("p");
      empty.className = "muted";
      empty.textContent = state.kioskState === "verified" ? "No enabled kiosks assigned to your account." : "Current kiosk state is unavailable.";
      els.kioskList.appendChild(empty);
      els.detailSection.classList.add("hidden");
      return;
    }
    if (!state.selectedKioskID || !state.kiosks.some((k) => k.kiosk_id === state.selectedKioskID)) {
      state.selectedKioskID = state.kiosks[0].kiosk_id;
    }
    for (const k of state.kiosks) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "kiosk-tile" + (k.kiosk_id === state.selectedKioskID ? " selected" : "");
      const head = document.createElement("div");
      head.className = "kiosk-tile-head";
      const title = document.createElement("strong");
      title.textContent = k.display_name || k.kiosk_id;
      const badge = document.createElement("span");
      const category = state.kioskState === "verified" ? k.status_category : "STALE";
      badge.className = statusBadgeClass(category);
      badge.textContent = category;
      head.appendChild(title);
      head.appendChild(badge);
      const sub = document.createElement("div");
      sub.className = "muted small";
      sub.textContent = `${k.kiosk_id}${k.location ? " · " + k.location : ""} · ${formatInventorySummary(k)}`;
      btn.appendChild(head);
      btn.appendChild(sub);
      btn.addEventListener("click", () => {
        state.selectedKioskID = k.kiosk_id;
        showBanner(els.detailFeedback, "", "info");
        renderKioskList();
        renderSelectedKiosk();
      });
      els.kioskList.appendChild(btn);
    }
    renderSelectedKiosk();
  }

  function renderSelectedKiosk() {
    const k = state.kiosks.find((item) => item.kiosk_id === state.selectedKioskID);
    if (!k) {
      els.detailSection.classList.add("hidden");
      return;
    }
    els.detailSection.classList.remove("hidden");
    els.detailTitle.textContent = k.display_name || k.kiosk_id;
    els.detailSubtitle.textContent = `${k.kiosk_id}${k.location ? " · " + k.location : ""}`;
    const verified = state.kioskState === "verified";
    const category = verified ? k.status_category : "STALE";
    els.detailBadge.className = statusBadgeClass(category);
    els.detailBadge.textContent = category;

    els.mConn.textContent = !verified ? "Last known · current state unverified" : k.connected ? (k.telemetry_fresh ? "Online (Fresh)" : "Online (Stale)") : "Offline";
    els.mInv.textContent = formatInventorySummary(k);
    els.mTray.textContent = k.paper_tray_status || "UNKNOWN";
    els.mMaint.textContent = k.maintenance ? k.maintenance.state : "NONE";

    showBanner(els.detailGuidance, k.fault_guidance || (k.availability_reason && k.status_category !== "READY" ? k.availability_reason : ""), "warn");
    if (k.maintenance && k.maintenance.state !== "NONE") {
      const m = k.maintenance;
      const errNote = m.last_error ? ` Last issue: ${m.last_error}` : "";
      showBanner(els.detailMaintBanner, `Maintenance ${m.state} (session ${m.session_id}, start_seq=${m.start_inventory_seq}).${errNote}`, "info");
    } else {
      showBanner(els.detailMaintBanner, "", "info");
    }

    const actions = computeActionState(k, state.inFlightMutation, verified);
    const stateReason = !verified ? "Refresh kiosk state before taking action." : "";
    els.startBtn.disabled = !actions.canStart;
    els.startReason.textContent = stateReason || actions.startReason || "Blocks customer admission and invalidates calibration.";
    els.refillBtn.disabled = !actions.canRefill;
    els.refillSheets.disabled = !actions.canRefill;
    els.refillCap.textContent = String(k.effective_capacity || 0);
    els.refillReason.textContent = stateReason || actions.refillReason || "Enter exact physical sheets loaded in tray.";
    els.endBtn.disabled = !actions.canEnd;
    els.endReason.textContent = stateReason || actions.endReason || "Requires healthy hardware and post-start calibration.";
  }

  const kioskRefresh = createKioskRefresh({
    async read() { return (await apiFetch("/api/attendant/kiosks", { cache: "no-store" })).kiosks; },
    onStart() {
      state.kioskState = "checking";
      renderKioskList();
    },
    onSuccess(kiosks) {
      state.kioskState = "verified";
      state.kiosks = kiosks;
      showBanner(els.globalBanner, "", "info");
      renderKioskList();
    },
    onFailure(err) {
      state.kioskState = "unavailable";
      if (err.status === 401) stopPolling();
      showBanner(els.globalBanner, `Kiosk state unavailable. ${err.message}`, "error");
      renderKioskList();
    }
  });

  function loadKiosks() {
    return state.user && !state.inFlightMutation ? kioskRefresh.refresh() : Promise.resolve(false);
  }

  function schedulePoll() {
    stopPolling();
    if (!state.user || state.inFlightMutation || document.visibilityState !== "visible") return;
    state.pollTimer = setTimeout(async () => {
      await loadKiosks();
      schedulePoll();
    }, POLL_INTERVAL_MS);
  }

  function stopPolling() {
    if (state.pollTimer) {
      clearTimeout(state.pollTimer);
      state.pollTimer = null;
    }
  }

  function showServiceUnavailable(msg) {
    state.user = null;
    stopPolling();
    els.loader.classList.add("hidden");
    els.portalView.classList.add("hidden");
    if (els.serviceMsg && msg) {
      els.serviceMsg.textContent = msg;
    }
    if (els.serviceView) {
      els.serviceView.classList.remove("hidden");
    }
  }

  function showPortalView(user) {
    state.user = user;
    els.loader.classList.add("hidden");
    if (els.serviceView) els.serviceView.classList.add("hidden");
    els.portalView.classList.remove("hidden");
    els.staffUser.textContent = user.username;
    els.staffRole.textContent = user.role;
    if (user.role === "ADMIN") {
      els.adminLink.classList.remove("hidden");
    } else {
      els.adminLink.classList.add("hidden");
    }
    loadKiosks().then(schedulePoll);
  }

  async function runMutation(kioskID, action, fn, successMsg) {
    const kiosk = state.kiosks.find(item => item.kiosk_id === kioskID);
    if (!state.user || state.selectedKioskID !== kioskID ||
        !computeActionState(kiosk, state.inFlightMutation, state.kioskState === "verified")[action]) return;
    state.inFlightMutation = true;
    kioskRefresh.invalidate();
    state.kioskState = "checking";
    renderKioskList();
    showBanner(els.detailFeedback, "", "info");
    let failure;
    try {
      await fn();
    } catch (err) {
      failure = err;
    }
    try {
      const refreshed = state.user && await kioskRefresh.afterMutation();
      if (state.selectedKioskID !== kioskID) return;
      if (failure) showBanner(els.detailFeedback, failure.message, "error");
      else if (refreshed) showBanner(els.detailFeedback, successMsg, "success");
      else showBanner(els.detailFeedback, "Action accepted. Current kiosk state could not be verified. Refresh before taking another action.", "warn");
    } finally {
      state.inFlightMutation = false;
      renderSelectedKiosk();
      schedulePoll();
    }
  }

  if (els.serviceRetryBtn) {
    els.serviceRetryBtn.addEventListener("click", () => {
      if (els.serviceRetryBtn.disabled) return;
      els.serviceRetryBtn.disabled = true;
      els.serviceRetryBtn.textContent = "Retrying...";
      if (els.serviceView) els.serviceView.classList.add("hidden");
      els.loader.classList.remove("hidden");
      initSession().finally(() => {
        if (els.serviceRetryBtn) {
          els.serviceRetryBtn.disabled = false;
          els.serviceRetryBtn.textContent = "Retry";
        }
      });
    });
  }

  els.logoutBtn.addEventListener("click", async () => {
    els.logoutBtn.disabled = true;
    const res = await window.XeroxGoStaffSession.performLogout();
    if (res.ok && res.redirectTo) {
      window.location.replace(res.redirectTo);
      return;
    }
    els.logoutBtn.disabled = false;
    showBanner(els.globalBanner, res.error || "Failed to sign out. Please try again.", "error");
  });

  els.refreshBtn.addEventListener("click", () => loadKiosks());

  els.startBtn.addEventListener("click", async () => {
    const k = state.kiosks.find((item) => item.kiosk_id === state.selectedKioskID);
    if (!k) return;
    const ok = await confirmDialog("Start Preventative Maintenance", `Block customer service and start maintenance on ${k.display_name || k.kiosk_id}?`);
    if (!ok) return;
    await runMutation(
      k.kiosk_id, "canStart",
      () => apiFetch(`/api/attendant/kiosks/${encodeURIComponent(k.kiosk_id)}/maintenance/start`, { method: "POST", body: "{}" }),
      "Maintenance started and confirmed by kiosk."
    );
  });

  els.refillForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    const k = state.kiosks.find((item) => item.kiosk_id === state.selectedKioskID);
    if (!k) return;
    const check = validateExactRefillInput(els.refillSheets.value, k.effective_capacity);
    if (!check.valid) {
      showBanner(els.detailFeedback, check.error, "error");
      return;
    }
    const maintSessID = (k.maintenance && k.maintenance.state === "ACTIVE") ? (k.maintenance.session_id || "") : "";
    await runMutation(
      k.kiosk_id, "canRefill",
      () => apiFetch(`/api/attendant/kiosks/${encodeURIComponent(k.kiosk_id)}/refill`, {
        method: "POST",
        body: JSON.stringify({
          sheets: check.sheets,
          maintenance_session_id: maintSessID,
        }),
      }),
      `Exact paper count calibrated to ${check.sheets} sheets.`
    );
  });

  els.endBtn.addEventListener("click", async () => {
    const k = state.kiosks.find((item) => item.kiosk_id === state.selectedKioskID);
    if (!k) return;
    const maintSessID = (k.maintenance && k.maintenance.session_id) ? k.maintenance.session_id : "";
    if (!maintSessID) {
      showBanner(els.detailFeedback, "Maintenance session ID is missing; refresh kiosk state.", "error");
      return;
    }
    const ok = await confirmDialog("End Maintenance", `Re-open customer service on ${k.display_name || k.kiosk_id}?`);
    if (!ok) return;
    await runMutation(
      k.kiosk_id, "canEnd",
      () => apiFetch(`/api/attendant/kiosks/${encodeURIComponent(k.kiosk_id)}/maintenance/end`, {
        method: "POST",
        body: JSON.stringify({ maintenance_session_id: maintSessID }),
      }),
      "Maintenance ended and kiosk returned to service."
    );
  });

  els.openPwBtn.addEventListener("click", () => els.pwSection.classList.remove("hidden"));
  els.closePwBtn.addEventListener("click", () => els.pwSection.classList.add("hidden"));
  els.pwForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    els.pwSubmit.disabled = true;
    showBanner(els.pwFeedback, "", "info");
    try {
      const res = await window.XeroxGoStaffSession.performPasswordChange({
        currentPassword: els.pwCur.value,
        newPassword: els.pwNew.value,
      });
      els.pwCur.value = "";
      els.pwNew.value = "";
      window.location.replace(res.redirectTo);
    } catch (err) {
      showBanner(els.pwFeedback, err.message, "error");
      els.pwSubmit.disabled = false;
    }
  });

  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "visible" && state.user) {
      if (!state.inFlightMutation) kioskRefresh.afterMutation().then(schedulePoll);
    } else {
      stopPolling();
      kioskRefresh.invalidate();
      state.kioskState = "unavailable";
      renderKioskList();
    }
  });

  async function initSession() {
    const session = window.XeroxGoStaffSession;
    const res = await session.resolveWorkspaceAccess({ targetRoute: "/attendant" });
    if (res.state === session.AUTH_STATE.AUTHENTICATED) {
      if (res.redirectTo) {
        window.location.replace(res.redirectTo);
        return;
      }
      showPortalView(res.user);
      return;
    }
    if (res.state === session.AUTH_STATE.SERVICE_UNAVAILABLE) {
      showServiceUnavailable(res.error);
      return;
    }
    window.location.replace(res.redirectTo || "/login?next=%2Fattendant");
  }

  initSession();
})();
