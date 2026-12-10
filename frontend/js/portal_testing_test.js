const test = require('node:test');
const assert = require('node:assert/strict');
const { createAvailabilityController } = require('./portal.js');

test('portal testing never changes order readiness and resets on failure', async () => {
  let response = { available: false, code: 'PRINTER_OFFLINE', portal_testing: true };
  const controller = createAvailabilityController({
    documentImpl: null,
    fetchImpl: async () => ({ status: 200, json: async () => response })
  });
  await controller.checkOnce();
  assert.equal(controller.getSnapshot().portalTesting, true);
  assert.equal(controller.getSnapshot().isReady, false);
  response = { available: false, code: 'PRINTER_OFFLINE' };
  await controller.checkOnce();
  assert.equal(controller.getSnapshot().portalTesting, false);
  assert.equal(controller.getSnapshot().isReady, false);
  response = { available: true, code: 'UNKNOWN', portal_testing: true };
  await controller.checkOnce();
  assert.equal(controller.getSnapshot().portalTesting, false);
  assert.equal(controller.getSnapshot().isReady, false);
  controller.stop();
});
