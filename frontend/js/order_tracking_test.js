const test = require('node:test');
const assert = require('node:assert/strict');
const { pollOrderStatus, describePINExpiry } = require('./portal.js');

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

test('PIN expiry is distinct from paid order state and missing expiry has no fallback', () => {
  assert.match(describePINExpiry(100, 101, 'PAID_WAITING'), /order remains active.*recovery help/);
  assert.match(describePINExpiry(100, 101, 'PAUSED_ERROR'), /order remains active/);
  assert.match(describePINExpiry(100, 101, 'PENDING_PAYMENT'), /check your order status before placing another order/i);
  assert.equal(describePINExpiry(NaN, 101, 'PENDING_PAYMENT'), 'PIN expiry unavailable.');
  assert.equal(describePINExpiry(100, 101, 'COMPLETED'), '');
});
