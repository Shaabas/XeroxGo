const test = require("node:test");
const assert = require("node:assert/strict");
const {
  statusBadgeClass,
  validateExactRefillInput,
  computeActionState,
  createKioskRefresh,
  formatInventorySummary,
} = require("./attendant.js");

test("Attendant Portal — statusBadgeClass maps operational categories", () => {
  assert.equal(statusBadgeClass("READY"), "badge badge-ready");
  assert.equal(statusBadgeClass("MAINTENANCE"), "badge badge-maintenance");
  assert.equal(statusBadgeClass("FAULT"), "badge badge-fault");
  assert.equal(statusBadgeClass("STALE"), "badge badge-stale");
  assert.equal(statusBadgeClass("OFFLINE"), "badge badge-offline");
});

test("Attendant Portal — validateExactRefillInput rejects invalid or over-capacity counts", () => {
  assert.equal(validateExactRefillInput("", 150).valid, false);
  assert.equal(validateExactRefillInput("-5", 150).valid, false);
  assert.equal(validateExactRefillInput("12.5", 150).valid, false);
  assert.equal(validateExactRefillInput("151", 150).valid, false);
  assert.equal(validateExactRefillInput("50", 0).valid, false);

  assert.deepEqual(validateExactRefillInput("0", 150), { valid: true, sheets: 0 });
  assert.deepEqual(validateExactRefillInput("80", 150), { valid: true, sheets: 80 });
});

test("Attendant Portal — computeActionState prevents double submission and reflects eligibility", () => {
  const kiosk = {
    connected: true, telemetry_fresh: true,
    eligibility: {
      can_start_maintenance: true,
      can_end_maintenance: false,
      can_refill: true,
      end_reason: "exact loaded-sheet calibration required",
    },
  };
  const idleActions = computeActionState(kiosk, false, true);
  assert.equal(idleActions.canStart, true);
  assert.equal(idleActions.canEnd, false);
  assert.equal(idleActions.canRefill, true);
  assert.equal(idleActions.endReason, "exact loaded-sheet calibration required");

  const busyActions = computeActionState(kiosk, true, true);
  assert.equal(busyActions.canStart, false);
  assert.equal(busyActions.canEnd, false);
  assert.equal(busyActions.canRefill, false);
});

test("Attendant Portal — formatInventorySummary shows calibrated state and sequence", () => {
  const text = formatInventorySummary({
    estimated_sheets: 42,
    effective_capacity: 150,
    inventory_calibrated: true,
    inventory_seq: 7,
  });
  assert.equal(text, "42 / 150 (Calibrated, seq 7)");
});

test("Attendant refresh fences a pre-mutation poll and fails closed on post-mutation failure", async () => {
  const kiosk = { connected: true, telemetry_fresh: true, eligibility: { can_refill: true } };
  let verified = false;
  const rendered = [];
  const requests = [];
  const refresh = createKioskRefresh({
    read: () => new Promise((resolve, reject) => requests.push({ resolve, reject })),
    onStart: () => { verified = false; },
    onSuccess: (kiosks) => { rendered.push(kiosks); verified = true; },
    onFailure: (error) => { rendered.push(error.message); verified = false; },
  });
  const first = refresh.refresh();
  requests[0].resolve([kiosk]);
  await first;
  assert.equal(computeActionState(kiosk, false, verified).canRefill, true);
  const before = refresh.refresh();
  refresh.invalidate();
  const after = refresh.afterMutation();
  assert.equal(requests.length, 2, "only one read at a time");
  requests[1].resolve([{ ...kiosk, estimated_sheets: 25 }]);
  await before;
  assert.equal(requests.length, 3, "successful mutation requires a new read");
  requests[2].reject(new Error("network unavailable"));
  assert.equal(await after, false);
  assert.equal(rendered.length, 2, "pre-mutation result was fenced");
  assert.equal(rendered[1], "network unavailable");
  assert.equal(computeActionState(kiosk, false, verified).canRefill, false);

  const retry = refresh.refresh();
  requests[3].resolve([{ ...kiosk, estimated_sheets: 90 }]);
  assert.equal(await retry, true);
  assert.equal(computeActionState(kiosk, false, verified).canRefill, true);
  assert.equal(computeActionState({ ...kiosk, telemetry_fresh: false }, false, true).canRefill, false);
});

test("Attendant resumes one poll after hide/show during maintenance even when verification fails", async () => {
  const { readFileSync } = require("node:fs");
  const { runInNewContext } = require("node:vm");
  const elements = new Map();
  function element() {
    return {
      classList: { add() {}, remove() {} },
      listeners: {},
      appendChild() {},
      addEventListener(event, fn) { this.listeners[event] = fn; },
    };
  }
  const document = {
    ...element(),
    visibilityState: "visible",
    getElementById(id) {
      if (!elements.has(id)) elements.set(id, element());
      return elements.get(id);
    },
    createElement: element,
  };
  const timers = new Map();
  let sequence = 0;
  const requests = [];
  const kiosk = {
    kiosk_id: "kiosk-1", connected: true, telemetry_fresh: true, status_category: "MAINTENANCE",
    maintenance: { state: "ACTIVE", session_id: "session-1" }, effective_capacity: 150,
    eligibility: { can_refill: true },
  };
  const reply = (body, status = 200) => ({
    ok: status === 200, status, text: async () => JSON.stringify(body),
  });
  let finishMutation;
  const mutationResponse = new Promise(resolve => { finishMutation = resolve; });
  let reads = 0;
  runInNewContext(readFileSync(require.resolve("./attendant.js"), "utf8"), {
    document,
    window: { XeroxGoStaffSession: {
      AUTH_STATE: { AUTHENTICATED: "authenticated" },
      resolveWorkspaceAccess: async () => ({ state: "authenticated", user: { username: "test", role: "ATTENDANT" } }),
    } },
    AbortController,
    fetch: async (url, options) => {
      requests.push([url, options.method || "GET"]);
      if (options.method === "POST") return mutationResponse;
      return ++reads === 2 ? reply({ error: "offline" }, 503) : reply({ kiosks: [kiosk] });
    },
    setTimeout(fn, delay) { timers.set(++sequence, { fn, delay }); return sequence; },
    clearTimeout(id) { timers.delete(id); },
  });
  await new Promise(resolve => setImmediate(resolve));
  const polls = () => [...timers].filter(([, timer]) => timer.delay === 3000);
  assert.equal(polls().length, 1);
  assert.equal(elements.get("refill-btn").disabled, false);

  elements.get("refill-sheets").value = "100";
  const mutation = elements.get("refill-form").listeners.submit({ preventDefault() {} });
  document.visibilityState = "hidden";
  document.listeners.visibilitychange();
  document.visibilityState = "visible";
  document.listeners.visibilitychange();
  assert.equal(polls().length, 0);
  assert.equal(reads, 1, "showing the tab must not start another read during a mutation");

  finishMutation(reply({}));
  await mutation;
  assert.deepEqual(requests, [
    ["/api/attendant/kiosks", "GET"],
    ["/api/attendant/kiosks/kiosk-1/refill", "POST"],
    ["/api/attendant/kiosks", "GET"],
  ]);
  assert.equal(elements.get("refill-btn").disabled, true, "failed fresh verification keeps controls disabled");
  assert.equal(polls().length, 1, "mutation completion must restore scheduled polling");

  const [pollId, poll] = polls()[0];
  timers.delete(pollId);
  await poll.fn();
  assert.equal(elements.get("refill-btn").disabled, false, "a later verified poll restores controls");
  assert.equal(polls().length, 1, "polling remains single-flight");
});
