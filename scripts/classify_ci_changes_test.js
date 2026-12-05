'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const { classifyChangedFiles } = require('./classify_ci_changes.js');

test('frontend-only changes run only core + frontend', () => {
  const res = classifyChangedFiles(['frontend/js/admin.js', 'frontend/admin.html']);
  assert.deepEqual({ core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    core: true, cloud: false, kiosk: false, emulator: false, frontend: true
  });
});

test('cloud-only changes run only core + cloud', () => {
  const res = classifyChangedFiles(['cloud-backend/internal/store/db.go', 'deploy/supabase/schema.sql']);
  assert.deepEqual({ core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    core: true, cloud: true, kiosk: false, emulator: false, frontend: false
  });
});

test('kiosk-only changes run only core + kiosk', () => {
  const res = classifyChangedFiles(['kiosk-daemon/internal/spooler/client.go', 'deploy/rpi-os/xeroxgo-kiosk.service']);
  assert.deepEqual({ core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    core: true, cloud: false, kiosk: true, emulator: false, frontend: false
  });
});

test('printer emulator changes run only core + emulator', () => {
  const res = classifyChangedFiles(['tools/printer-emulator/snmp_responder.go']);
  assert.deepEqual({ core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    core: true, cloud: false, kiosk: false, emulator: true, frontend: false
  });
});

test('shared contract changes trigger all gates', () => {
  const res = classifyChangedFiles(['pkg/contracts/models.go']);
  assert.deepEqual({ core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    core: true, cloud: true, kiosk: true, emulator: true, frontend: true
  });
});

test('dependency and CI config changes trigger all gates', () => {
  for (const path of ['go.work', 'go.work.sum', '.github/workflows/ci.yml', 'scripts/verify_gate.sh', 'Dockerfile', 'render.yaml']) {
    const res = classifyChangedFiles([path]);
    assert.deepEqual({ core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
      core: true, cloud: true, kiosk: true, emulator: true, frontend: true
    }, `expected ${path} to trigger all gates`);
  }
});

test('unknown or unclassified changes default to full verification', () => {
  const res = classifyChangedFiles(['scripts/deploy_pi.sh']);
  assert.deepEqual({ core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    core: true, cloud: true, kiosk: true, emulator: true, frontend: true
  });
});

test('empty file list defaults to full verification', () => {
  const res = classifyChangedFiles([]);
  assert.deepEqual({ core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    core: true, cloud: true, kiosk: true, emulator: true, frontend: true
  });
});

test('forceFull always triggers all gates', () => {
  const res = classifyChangedFiles(['frontend/index.html'], { forceFull: true });
  assert.deepEqual({ core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    core: true, cloud: true, kiosk: true, emulator: true, frontend: true
  });
});
