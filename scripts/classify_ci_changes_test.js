'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { execFileSync } = require('node:child_process');
const { classifyChangedFiles, classifyGitRevisionRange } = require('./classify_ci_changes.js');

function git(cwd, ...args) {
  return execFileSync('git', args, { cwd, encoding: 'utf8', stdio: ['pipe', 'pipe', 'pipe'] }).trim();
}

function initTempRepo(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'xeroxgo-ci-test-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  git(dir, 'init');
  git(dir, 'config', 'user.email', 'ci-test@xeroxgo.test');
  git(dir, 'config', 'user.name', 'CI Test');
  fs.mkdirSync(path.join(dir, 'frontend'), { recursive: true });
  fs.mkdirSync(path.join(dir, 'cloud-backend'), { recursive: true });
  fs.mkdirSync(path.join(dir, 'kiosk-daemon'), { recursive: true });
  fs.writeFileSync(path.join(dir, 'frontend', 'app.js'), 'console.log(1);\n');
  fs.writeFileSync(path.join(dir, 'cloud-backend', 'main.go'), 'package main\n');
  fs.writeFileSync(path.join(dir, 'kiosk-daemon', 'old.go'), 'package main\n');
  git(dir, 'add', '.');
  git(dir, 'commit', '-m', 'base');
  const baseSha = git(dir, 'rev-parse', 'HEAD');
  return { dir, baseSha };
}

test('frontend-only changes run only core + frontend', () => {
  const res = classifyChangedFiles(['frontend/js/portal.js', 'frontend/index.html']);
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
  assert.deepEqual({ full: res.full, core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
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
  for (const p of [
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
    const res = classifyChangedFiles([p]);
    assert.deepEqual({ full: res.full, core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
      full: true, core: true, cloud: true, kiosk: true, emulator: true, frontend: true
    }, `expected ${p} to trigger full verification`);
  }
});

test('malformed diff entries (missing rename/copy/modify path) fall back to full verification', () => {
  for (const input of [
    ['R100\t'],
    ['R100\tfrontend/only-one-path.js'],
    ['C100\tcloud-backend/only-one-path.go'],
    ['M\t'],
    ['D'],
    ['scripts/deploy_pi.sh'],
    []
  ]) {
    const res = classifyChangedFiles(input);
    assert.deepEqual({ full: res.full, core: res.core, cloud: res.cloud, kiosk: res.kiosk, emulator: res.emulator, frontend: res.frontend }, {
      full: true, core: true, cloud: true, kiosk: true, emulator: true, frontend: true
    });
  }
});

test('temporary git repo: component-scoped, rename, deletion, and fallback comparison', (t) => {
  const { dir, baseSha } = initTempRepo(t);

  // Branch 1: frontend-only change + synthetic merge commit against updated base
  git(dir, 'checkout', '-b', 'pr-frontend');
  fs.writeFileSync(path.join(dir, 'frontend', 'app.js'), 'console.log(2);\n');
  git(dir, 'add', 'frontend/app.js');
  git(dir, 'commit', '-m', 'frontend change');
  const prHead = git(dir, 'rev-parse', 'HEAD');

  // Advance base with an unrelated doc commit and create synthetic PR merge commit
  git(dir, 'checkout', baseSha);
  git(dir, 'checkout', '-b', 'main-moved');
  fs.writeFileSync(path.join(dir, 'README.md'), '# hello\n');
  git(dir, 'add', 'README.md');
  git(dir, 'commit', '-m', 'advance base');
  const movedBaseSha = git(dir, 'rev-parse', 'HEAD');
  git(dir, 'merge', '--no-ff', '-m', 'synthetic PR merge', prHead);
  const syntheticMergeSha = git(dir, 'rev-parse', 'HEAD');

  const feRes = classifyGitRevisionRange(dir, movedBaseSha, syntheticMergeSha);
  assert.deepEqual({ full: feRes.full, core: feRes.core, cloud: feRes.cloud, kiosk: feRes.kiosk, emulator: feRes.emulator, frontend: feRes.frontend }, {
    full: false, core: true, cloud: false, kiosk: false, emulator: false, frontend: true
  });

  // Branch 2: rename frontend/app.js -> cloud-backend/moved.go + delete kiosk-daemon/old.go
  git(dir, 'checkout', '-b', 'pr-rename-delete', movedBaseSha);
  git(dir, 'mv', 'frontend/app.js', 'cloud-backend/moved.go');
  git(dir, 'rm', 'kiosk-daemon/old.go');
  git(dir, 'commit', '-m', 'rename and delete');
  const renameHead = git(dir, 'rev-parse', 'HEAD');

  const rdRes = classifyGitRevisionRange(dir, movedBaseSha, renameHead);
  assert.deepEqual({ full: rdRes.full, core: rdRes.core, cloud: rdRes.cloud, kiosk: rdRes.kiosk, emulator: rdRes.emulator, frontend: rdRes.frontend }, {
    full: false, core: true, cloud: true, kiosk: true, emulator: false, frontend: true
  });

  // Missing / invalid SHA falls back to comprehensive verification
  const badRes = classifyGitRevisionRange(dir, '0000000000000000000000000000000000000000', renameHead);
  assert.equal(badRes.full, true);
  assert.equal(badRes.reason, 'git-revision-comparison-failed');
});

test('staff auth contract changes on either backend or frontend trigger both cloud and frontend', () => {
  const backendAuth = classifyChangedFiles(['cloud-backend/cmd/server/staff_auth_handler.go']);
  assert.equal(backendAuth.cloud, true);
  assert.equal(backendAuth.frontend, true);

  const frontendAuth = classifyChangedFiles(['frontend/js/staff_session.js']);
  assert.equal(frontendAuth.cloud, true);
  assert.equal(frontendAuth.frontend, true);

  const integrationTest = classifyChangedFiles(['tests/staff_auth_browser_test.js']);
  assert.equal(integrationTest.cloud, true);
  assert.equal(integrationTest.frontend, true);

  const routeRegistration = classifyChangedFiles(['cloud-backend/cmd/server/main.go']);
  assert.equal(routeRegistration.cloud, true);
  assert.equal(routeRegistration.frontend, true);
});

test('availability backend and browser integration changes trigger both cloud and frontend', () => {
  for (const p of [
    'cloud-backend/cmd/server/session_handler.go',
    'cloud-backend/internal/ws/hub.go',
    'cloud-backend/cmd/server/availability_contract_test.go',
    'tests/availability_browser_test.js'
  ]) {
    const res = classifyChangedFiles([p]);
    assert.equal(res.cloud, true, `expected ${p} to trigger cloud`);
    assert.equal(res.frontend, true, `expected ${p} to trigger frontend`);
  }
});
