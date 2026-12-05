'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const { classifyChangedFiles } = require('./classify_ci_changes.js');

test('frontend-only changes run only core + frontend', () => {
  const res = classifyChangedFiles(['frontend/js/admin.js', 'frontend/admin.html']);
  assert.deepEqual({ full: res.full, core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    full: false, core: true, cloud: false, kiosk: false, emulator: false, frontend: true
  });
});

test('cloud-only changes run only core + cloud', () => {
  const res = classifyChangedFiles(['cloud-backend/internal/store/db.go', 'deploy/supabase/schema.sql']);
  assert.deepEqual({ full: res.full, core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    full: false, core: true, cloud: true, kiosk: false, emulator: false, frontend: false
  });
});

test('kiosk changes trigger core + kiosk + cloud (due to multi_doc_e2e_test.go)', () => {
  const res = classifyChangedFiles(['kiosk-daemon/internal/spooler/client.go', 'deploy/rpi-os/xeroxgo-kiosk.service']);
  assert.deepEqual({ full: res.full, core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    full: false, core: true, cloud: true, kiosk: true, emulator: false, frontend: false
  });
});

test('printer emulator changes trigger core + emulator + kiosk + cloud', () => {
  const res = classifyChangedFiles(['tools/printer-emulator/snmp_responder.go']);
  assert.deepEqual({ full: res.full, core: res.core, cloud: true, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    full: false, core: true, cloud: true, kiosk: true, emulator: true, frontend: false
  });
});

test('renamed files in git diff --name-status check BOTH old and new paths', () => {
  const res = classifyChangedFiles(['R100\tfrontend/old.js\tcloud-backend/new.go']);
  assert.deepEqual({ full: res.full, core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    full: false, core: true, cloud: true, kiosk: false, emulator: false, frontend: true
  });
});

test('deleted files in git diff --name-status trigger affected components', () => {
  const res = classifyChangedFiles(['D\tkiosk-daemon/internal/state/old.go']);
  assert.deepEqual({ full: res.full, core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    full: false, core: true, cloud: true, kiosk: true, emulator: false, frontend: false
  });
});

test('shared contract changes trigger full verification', () => {
  const res = classifyChangedFiles(['pkg/contracts/models.go']);
  assert.deepEqual({ full: res.full, core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    full: true, core: true, cloud: true, kiosk: true, emulator: true, frontend: true
  });
});

test('workspace, module dependency, and CI config changes trigger full verification', () => {
  for (const path of [
    'go.work',
    'go.work.sum',
    'cloud-backend/go.mod',
    'kiosk-daemon/go.sum',
    'tools/printer-emulator/go.mod',
    '.github/workflows/ci.yml',
    'scripts/verify_gate.sh',
    'scripts/classify_ci_changes.js',
    'scripts/evaluate_ci_gates.js',
    'Dockerfile',
    'render.yaml'
  ]) {
    const res = classifyChangedFiles([path]);
    assert.deepEqual({ full: res.full, core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
      full: true, core: true, cloud: true, kiosk: true, emulator: true, frontend: true
    }, `expected ${path} to trigger full verification`);
  }
});

test('unknown, empty, or malformed diff lines default to full verification', () => {
  for (const input of [['scripts/deploy_pi.sh'], [], ['R100\t']]) {
    const res = classifyChangedFiles(input);
    assert.deepEqual({ full: res.full, core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
      full: true, core: true, cloud: true, kiosk: true, emulator: true, frontend: true
    });
  }
});

test('forceFull always triggers full verification', () => {
  const res = classifyChangedFiles(['frontend/index.html'], { forceFull: true });
  assert.deepEqual({ full: res.full, core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
    full: true, core: true, cloud: true, kiosk: true, emulator: true, frontend: true
  });
});
