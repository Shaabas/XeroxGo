const test = require("node:test");
const assert = require("node:assert/strict");
const {
  statusBadgeClass,
  validateExactRefillInput,
  computeActionState,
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
    eligibility: {
      can_start_maintenance: true,
      can_end_maintenance: false,
      can_refill: true,
      end_reason: "exact loaded-sheet calibration required",
    },
  };
  const idleActions = computeActionState(kiosk, false);
  assert.equal(idleActions.canStart, true);
  assert.equal(idleActions.canEnd, false);
  assert.equal(idleActions.canRefill, true);
  assert.equal(idleActions.endReason, "exact loaded-sheet calibration required");

  const busyActions = computeActionState(kiosk, true);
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
