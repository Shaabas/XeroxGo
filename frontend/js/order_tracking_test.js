const test = require('node:test');
const assert = require('node:assert/strict');
const { pollOrderStatus, checkoutState } = require('./portal.js');

test('Status polls wait for the body, fence stopped orders, and stop at persisted completion', async (t) => {
  let resolveOld;
  let oldSignal;
  const updates = [];
  const stopOld = pollOrderStatus({
    orderId: 'old', intervalMs: 5, timeoutMs: 1000,
    fetchImpl: async (_, opts) => {
      oldSignal = opts.signal;
      return { ok: true, json: () => new Promise(resolve => { resolveOld = resolve; }) };
    },
    onStatus: data => updates.push(data.status),
    onUnavailable: () => updates.push('unavailable'),
  });
  t.after(stopOld);
  await new Promise(resolve => setTimeout(resolve, 15));
  assert.ok(resolveOld, 'response body has started');
  const oldBody = resolveOld;
  await new Promise(resolve => setTimeout(resolve, 15));
  assert.equal(resolveOld, oldBody, 'no second poll while the first body is pending');
  stopOld();
  assert.equal(oldSignal.aborted, true);
  const stopNew = pollOrderStatus({
    orderId: 'new', intervalMs: 5, timeoutMs: 1000,
    fetchImpl: async () => ({ ok: true, json: async () => ({ order_id: 'new', status: 'COMPLETED' }) }),
    onStatus: data => updates.push(data.status),
    onUnavailable: () => updates.push('unavailable'),
  });
  t.after(stopNew);
  oldBody({ order_id: 'old', status: 'PRINTING' });
  await new Promise(resolve => setTimeout(resolve, 20));
  assert.deepEqual(updates, ['COMPLETED']);
});

test('A stalled response body times out and its late result cannot overwrite recovery', async (t) => {
  const requests = [];
  const seen = [];
  let resolveSlow;
  const done = new Promise(resolve => {
    const stop = pollOrderStatus({
      orderId: 'active', intervalMs: 2, timeoutMs: 15,
      fetchImpl: async (_, opts) => {
        requests.push(opts.signal);
        return { ok: true, json: requests.length === 1
          ? () => new Promise(resolve => { resolveSlow = resolve; })
          : async () => ({ order_id: 'active', status: 'COMPLETED' }) };
      },
      onStatus: status => { seen.push(status.status); resolve(); },
      onUnavailable: () => seen.push('unavailable'),
    });
    t.after(stop);
  });
  await done;
  assert.equal(requests[0].aborted, true);
  resolveSlow({ order_id: 'active', status: 'PRINTING' });
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(seen, ['unavailable', 'COMPLETED']);
});

const now = Date.parse('2026-12-09T00:00:00Z');
const expiry = new Date(now + 61000).toISOString();
const unpaid = { status: 'PENDING_PAYMENT', pin_expires_at: expiry, pin_expired: false };
const paid = { status: 'PAID_WAITING', pin_expires_at: '2100-01-01T00:00:00Z' };

test('Unpaid PIN counts down in MM:SS and cannot be copied or replaced at local zero', () => {
  assert.equal(checkoutState(unpaid, now, true).expiryText, 'PIN expires in 01:01');
  assert.equal(checkoutState(unpaid, now + 60500, true).expiryText, 'PIN expires in 00:01');
  const zero = checkoutState(unpaid, now + 61000, true);
  assert.equal(zero.title, 'Your PIN has expired');
  assert.equal(zero.icon, 'warning');
  assert.equal(zero.expiryText, '');
  assert.equal(zero.countingDown, false);
  assert.equal(zero.showPIN, false);
  assert.equal(zero.showPaymentNotice, false);
  assert.equal(zero.canStartNewOrder, false);
  const confirmed = { ...unpaid, pin_expired: true };
  assert.equal(checkoutState(confirmed, now + 61000, true).canStartNewOrder, false, 'missing permission fails closed');
  const replaceable = { ...confirmed, can_start_new_order: true };
  assert.equal(checkoutState(replaceable, now + 61000, true).canStartNewOrder, true);
  assert.equal(checkoutState(replaceable, now + 61000, false).canStartNewOrder, false);
  assert.equal(checkoutState(confirmed, now, true).showPIN, false, 'server expiry wins if the browser clock is behind');
});

test('An active checkout holds an expired unpaid order until the server permits replacement', () => {
  const active = { ...unpaid, pin_expired: true, can_start_new_order: false };
  const state = checkoutState(active, now + 61000, true);
  assert.match(state.message, /Checkout is still in progress/);
  assert.equal(state.showPIN, false);
  assert.equal(state.countingDown, false);
  assert.equal(state.canStartNewOrder, false);
  const outage = checkoutState(active, now + 61000, false);
  assert.match(outage.message, /Checking payment status/);
  assert.equal(outage.canStartNewOrder, false);
});

test('Payment confirmation before or after local zero supersedes expiry and hides the PIN controls', () => {
  for (const elapsed of [60000, 62000]) {
    const waiting = checkoutState(paid, now + elapsed, true);
    assert.equal(waiting.title, 'Payment received');
    assert.equal(waiting.showPIN, false);
    assert.equal(waiting.icon, 'card');
    assert.equal(waiting.progress, null);
    assert.equal(waiting.countingDown, false);
    assert.equal(waiting.expiryText, '');
    assert.equal(waiting.showPaymentNotice, false);
    assert.equal(waiting.canStartNewOrder, false);
  }
  const unavailable = checkoutState(paid, now + 62000, false);
  assert.equal(unavailable.title, 'Payment received');
  assert.equal(unavailable.showPIN, false);
  assert.equal(unavailable.canStartNewOrder, false);
});

test('Every later lifecycle state removes payment controls and preserves authoritative progress', () => {
  for (const [status, icon, progress] of [
    ['DISPATCHED', 'send', null],
    ['SPOOLING', 'files', null],
    ['PRINTING', 'printer', 99],
    ['PAUSED_ERROR', 'warning', 99],
    ['FAILED_REFUNDABLE', 'warning', 99],
    ['COMPLETED', 'check', 100],
  ]) {
    const snapshot = { ...paid, status, total_pages: 5, pages_printed: 5, total_documents: 2, completed_documents: 1 };
    const state = checkoutState(snapshot, now, true);
    assert.equal(state.icon, icon);
    assert.equal(state.showPIN, false);
    assert.equal(state.expiryText, '');
    assert.equal(state.countingDown, false);
    assert.equal(state.showPaymentNotice, false);
    assert.equal(state.canStartNewOrder, status === 'COMPLETED');
    assert.equal(state.progress, progress);
    if (progress === null) assert.equal(state.details, '');
    else assert.match(state.details, /1 of 2 documents complete/);
    if (status === 'PRINTING') assert.match(state.details, /5 of 5 pages recorded/);
  }
});

test('Paper jam and refundable failure describe eligibility without promising a refund was initiated', () => {
  const jam = checkoutState({ status: 'PAUSED_ERROR', error_reason: 'Paper jam' }, now, true);
  assert.equal(jam.message, 'A paper jam interrupted printing. If your order can’t be completed, it’s eligible for a refund.');
  assert.equal(jam.details, '');
  assert.equal(checkoutState({ status: 'PAUSED_ERROR', error_reason: 'paper_jam' }, now, true).message, jam.message);
  const failed = checkoutState({ status: 'FAILED_REFUNDABLE', error_reason: 'Print engine stopped' }, now, true);
  assert.match(failed.message, /eligible for a refund/);
  assert.match(failed.details, /Print engine stopped/);
  assert.equal(failed.canStartNewOrder, false);
  assert.doesNotMatch(failed.message, /attendant|initiated|refunded|reprint/i);
});

test('Missing or invalid unpaid expiry withholds PIN controls and does not fall back to a timer', () => {
  for (const pin_expires_at of [undefined, null, 'invalid', 123]) {
    const state = checkoutState({ status: 'PENDING_PAYMENT', pin_expires_at }, now, true);
    assert.equal(state.expiryText, '');
    assert.equal(state.countingDown, false);
    assert.equal(state.showPIN, false);
    assert.equal(state.canStartNewOrder, false);
    assert.match(state.message, /validity is unavailable/);
    assert.equal(state.icon, 'offline');
  }
  assert.equal(checkoutState(null, now, true).title, 'Checking your order');
});
