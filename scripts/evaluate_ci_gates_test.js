'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { evaluateAggregateGates } = require('./evaluate_ci_gates.js');

function baseEnv(overrides = {}) {
  return {
    EVENT_NAME: 'pull_request',
    FORCE_FULL: '',
    DETECT_RESULT: 'success',
    IS_FULL: 'false',
    REQ_CORE: 'true',
    RES_CORE: 'success',
    REQ_CLOUD: 'false',
    RES_CLOUD: 'skipped',
    REQ_KIOSK: 'false',
    RES_KIOSK: 'skipped',
    REQ_EMULATOR: 'false',
    RES_EMULATOR: 'skipped',
    REQ_FRONTEND: 'true',
    RES_FRONTEND: 'success',
    ...overrides
  };
}

test('aggregate gates pass for valid component-scoped PR run', () => {
  const out = evaluateAggregateGates(baseEnv());
  assert.equal(out.ok, true);
});

test('aggregate gates pass for valid comprehensive run', () => {
  const out = evaluateAggregateGates(baseEnv({
    EVENT_NAME: 'push',
    IS_FULL: 'true',
    REQ_CLOUD: 'true', RES_CLOUD: 'success',
    REQ_KIOSK: 'true', RES_KIOSK: 'success',
    REQ_EMULATOR: 'true', RES_EMULATOR: 'success',
    REQ_FRONTEND: 'true', RES_FRONTEND: 'success'
  }));
  assert.equal(out.ok, true);
});

test('aggregate gates independently enforce comprehensive verification on push and manual full runs even if IS_FULL=false', () => {
  const pushPartial = evaluateAggregateGates(baseEnv({
    EVENT_NAME: 'push',
    IS_FULL: 'false',
    REQ_CLOUD: 'false', RES_CLOUD: 'skipped'
  }));
  assert.equal(pushPartial.ok, false);

  const manualFullPartial = evaluateAggregateGates(baseEnv({
    EVENT_NAME: 'workflow_dispatch',
    FORCE_FULL: 'true',
    IS_FULL: 'false',
    REQ_CLOUD: 'false', RES_CLOUD: 'skipped'
  }));
  assert.equal(manualFullPartial.ok, false);
});

test('aggregate gates reject missing or invalid outputs', () => {
  assert.equal(evaluateAggregateGates(baseEnv({ IS_FULL: '' })).ok, false);
  assert.equal(evaluateAggregateGates(baseEnv({ REQ_CLOUD: '' })).ok, false);
  assert.equal(evaluateAggregateGates(baseEnv({ REQ_CORE: 'false', RES_CORE: 'skipped' })).ok, false);
  assert.equal(evaluateAggregateGates(baseEnv({ DETECT_RESULT: 'failure' })).ok, false);
});

test('aggregate gates require every component when IS_FULL=true', () => {
  const out = evaluateAggregateGates(baseEnv({
    IS_FULL: 'true',
    REQ_CLOUD: 'false', RES_CLOUD: 'skipped'
  }));
  assert.equal(out.ok, false);
});

test('aggregate gates fail when any required job fails, is cancelled, or is unexpectedly skipped', () => {
  for (const badState of ['failure', 'cancelled', 'skipped', '']) {
    const out = evaluateAggregateGates(baseEnv({ RES_FRONTEND: badState }));
    assert.equal(out.ok, false, `expected failure when RES_FRONTEND=${badState}`);
  }
});

test('ci.yml uses literal fetch-depth: 0 for detect-changes and --git-diff classification', () => {
  const yml = fs.readFileSync(path.join(__dirname, '..', '.github', 'workflows', 'ci.yml'), 'utf8');
  assert.match(yml, /fetch-depth:\s*0/);
  assert.doesNotMatch(yml, /git fetch --no-tags --depth=0/);
  assert.match(yml, /--git-diff "\$BASE_SHA" "\$TESTED_SHA"/);
  assert.match(yml, /needs: \[ verify \]/);
  assert.match(yml, /github\.event_name == 'push' && github\.ref == 'refs\/heads\/main' && needs\.verify\.result == 'success' && vars\.XEROXGO_DEPLOY_ENABLED == 'true'/);
});
