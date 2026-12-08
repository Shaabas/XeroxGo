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
