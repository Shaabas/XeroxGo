const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const net = require('node:net');
const os = require('node:os');
const path = require('node:path');
const { spawn, execFileSync } = require('node:child_process');
const { chromium } = require('../frontend/node_modules/playwright-core');

const REPO_ROOT = path.resolve(__dirname, '..');
const BACKEND_DIR = path.join(REPO_ROOT, 'cloud-backend');

const SELECTED_CASES = (() => {
  const raw = (process.env.QUALIFY_CASES || '').trim();
  if (!raw) return null;
  return new Set(raw.split(',').map((s) => s.trim()).filter(Boolean));
})();

function shouldRunCase(id) {
  return !SELECTED_CASES || SELECTED_CASES.has(String(id));
}

function findBrowserExecutable() {
  const candidates = [
    process.env.PLAYWRIGHT_EXECUTABLE_PATH,
    process.env.CHROME_BIN,
    '/usr/bin/google-chrome',
    '/usr/bin/chromium',
    '/usr/bin/chromium-browser',
  ].filter(Boolean);
  for (const p of candidates) {
    if (fs.existsSync(p)) return p;
  }
  return null;
}

function getFreePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.listen(0, '127.0.0.1', () => {
      const { port } = srv.address();
      srv.close((err) => (err ? reject(err) : resolve(port)));
    });
    srv.on('error', reject);
  });
}

function stopChildProcess(proc, timeoutMs = 4000) {
  return new Promise((resolve) => {
    if (!proc || proc.exitCode !== null || proc.signalCode !== null) {
      resolve();
      return;
    }
    const timer = setTimeout(() => {
      try { proc.kill('SIGKILL'); } catch (_) {}
      resolve();
    }, timeoutMs);
    proc.once('exit', () => {
      clearTimeout(timer);
      resolve();
    });
    try {
      proc.kill('SIGTERM');
    } catch (_) {
      clearTimeout(timer);
      resolve();
    }
  });
}

async function waitForServer(baseUrl, timeoutMs = 15000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      const res = await fetch(`${baseUrl}/qualify/info`);
      if (res.ok) return await res.json();
    } catch (_) {}
    await new Promise((r) => setTimeout(r, 200));
  }
  throw new Error(`qualify-uploads did not start within ${timeoutMs}ms`);
}

test('R1 Live Supabase Signed Resumable TUS Qualification', { timeout: 1_200_000 }, async (t) => {
  if (!process.env.XEROXGO_STORAGE_URL || !process.env.XEROXGO_STORAGE_SECRET_KEY) {
    throw new Error('XEROXGO_STORAGE_URL and XEROXGO_STORAGE_SECRET_KEY are required for live Supabase qualification');
  }
  const browserPath = findBrowserExecutable();
  assert.ok(browserPath, 'Chrome/Chromium executable not found');

  const port = await getFreePort();
  const baseUrl = `http://127.0.0.1:${port}`;
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'xeroxgo-qualify-'));
  const binPath = path.join(tmpDir, 'qualify-uploads');
  execFileSync('go', ['build', '-o', binPath, './cmd/qualify-uploads'], {
    cwd: BACKEND_DIR,
    stdio: 'inherit',
  });
  const proc = spawn(binPath, [], {
    cwd: BACKEND_DIR,
    env: {
      ...process.env,
      QUALIFY_ADDR: `127.0.0.1:${port}`,
      QUALIFY_TUS_JS_PATH: path.join(REPO_ROOT, 'frontend/node_modules/tus-js-client/dist/tus.min.js'),
    },
    stdio: ['ignore', 'pipe', 'pipe'],
  });

  let stderrBuf = '';
  proc.stderr.on('data', (d) => { stderrBuf += d.toString(); });

  let browser;
  try {
    const info = await waitForServer(baseUrl);
    console.log('Qualification harness info:', info);

    browser = await chromium.launch({
      executablePath: browserPath,
      headless: true,
      args: ['--no-sandbox', '--disable-dev-shm-usage'],
    });
    const context = await browser.newContext();
    const page = await context.newPage();
    await page.goto(baseUrl, { waitUntil: 'networkidle' });

    await page.evaluate(() => {
      window.makeSyntheticFile = (name, sizeBytes, seed = 1) => {
        const chunk = new Uint8Array(Math.min(sizeBytes, 1024 * 1024));
        for (let i = 0; i < chunk.length; i++) {
          chunk[i] = (i * 31 + seed) & 0xff;
        }
        const parts = [];
        let remaining = sizeBytes;
        while (remaining > 0) {
          const take = Math.min(remaining, chunk.length);
          parts.push(take === chunk.length ? chunk : chunk.subarray(0, take));
          remaining -= take;
        }
        return new File(parts, name, { type: 'application/pdf' });
      };
    });

    if (shouldRunCase(1)) {
      await t.test('1. 49,999,999 bytes accepted and verified', async () => {
        const res = await page.evaluate(async () => {
          const file = window.makeSyntheticFile('49999999.pdf', 49_999_999, 11);
          const up = await window.qualifyUpload({ file, draftId: 'draft-49m' });
          if (up.stage !== 'tus_success') return { stage: up.stage, status: up.status, error: up.error };
          const compRes = await fetch('/qualify/complete', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              upload_id: up.signMeta.upload_id,
              draft_id: 'draft-49m',
            }),
          });
          return { stage: up.stage, compStatus: compRes.status, compBody: await compRes.json() };
        });
        assert.equal(res.stage, 'tus_success', res.error || 'upload failed');
        assert.equal(res.compStatus, 200);
        assert.equal(res.compBody.actual_size, 49_999_999);
      });
    }

    if (shouldRunCase(2)) {
      await t.test('2. 50,000,000 bytes accepted and verified', async () => {
        const res = await page.evaluate(async () => {
          const file = window.makeSyntheticFile('50000000.pdf', 50_000_000, 22);
          const up = await window.qualifyUpload({ file, draftId: 'draft-50m' });
          if (up.stage !== 'tus_success') return { stage: up.stage, status: up.status, error: up.error };
          const compRes = await fetch('/qualify/complete', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              upload_id: up.signMeta.upload_id,
              draft_id: 'draft-50m',
            }),
          });
          return { stage: up.stage, compStatus: compRes.status, compBody: await compRes.json() };
        });
        assert.equal(res.stage, 'tus_success', res.error || 'upload failed');
        assert.equal(res.compStatus, 200);
        assert.equal(res.compBody.actual_size, 50_000_000);
      });
    }

    if (shouldRunCase(3)) {
      await t.test('3. 50,000,001 bytes rejected by app admission and storage enforcement', async () => {
        const signRes = await fetch(`${baseUrl}/qualify/sign`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            draft_id: 'draft-over',
            filename: 'over.pdf',
            size_bytes: 50_000_001,
          }),
        });
        assert.equal(signRes.status, 413);

        const validSignRes = await fetch(`${baseUrl}/qualify/sign`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            draft_id: 'draft-over-storage',
            filename: 'over-storage.pdf',
            size_bytes: 1024,
          }),
        });
        assert.equal(validSignRes.status, 200);
        const validSign = await validSignRes.json();

        const storageStatus = await page.evaluate(async (s) => {
          const b64 = (str) => btoa(unescape(encodeURIComponent(str)));
          const meta = [
            `bucketName ${b64(s.bucket)}`,
            `objectName ${b64(s.object_key)}`,
            `contentType ${b64('application/pdf')}`,
          ].join(',');
          const resp = await fetch(s.endpoint, {
            method: 'POST',
            headers: {
              'Tus-Resumable': '1.0.0',
              'Upload-Length': '50000001',
              'Upload-Metadata': meta,
              'x-signature': s.token,
              'x-upsert': 'false',
            },
          });
          return { status: resp.status, text: await resp.text() };
        }, validSign);
        console.log('Storage 50,000,001 bytes enforcement:', storageStatus);
        assert.equal(storageStatus.status, 413);
      });
    }

    if (shouldRunCase(4)) {
      await t.test('4. Three independent 40 MB documents within one shared draft (combined > 50 MB, max 2 simultaneous)', async () => {
        const sharedDraftId = 'draft-shared-multi';
        const runOne = (idx, seed) => page.evaluate(async ({ idx, seed, sharedDraftId }) => {
          const size = 40 * 1024 * 1024;
          const file = window.makeSyntheticFile(`40mb-${idx}.pdf`, size, seed);
          const up = await window.qualifyUpload({ file, draftId: sharedDraftId });
          if (up.stage !== 'tus_success') return { stage: up.stage, status: up.status, error: up.error };
          const compRes = await fetch('/qualify/complete', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              upload_id: up.signMeta.upload_id,
              draft_id: sharedDraftId,
            }),
          });
          const compBody = await compRes.json();
          return {
            stage: up.stage,
            compStatus: compRes.status,
            uploadId: up.signMeta.upload_id,
            objectKey: up.signMeta.object_key,
            actualSize: compBody.actual_size,
          };
        }, { idx, seed, sharedDraftId });

        const [r1, r2] = await Promise.all([runOne(1, 31), runOne(2, 32)]);
        assert.equal(r1.compStatus, 200);
        assert.equal(r2.compStatus, 200);
        const r3 = await runOne(3, 33);
        assert.equal(r3.compStatus, 200);
        assert.equal(r1.actualSize + r2.actualSize + r3.actualSize, 3 * 40 * 1024 * 1024);
        assert.equal(new Set([r1.objectKey, r2.objectKey, r3.objectKey]).size, 3);
        console.log('Shared draft multi-doc result:', {
          draftId: sharedDraftId,
          combinedBytes: r1.actualSize + r2.actualSize + r3.actualSize,
          keys: [r1.objectKey, r2.objectKey, r3.objectKey],
        });
      });
    }

    if (shouldRunCase(5)) {
      await t.test('5. Interrupted upload resumes from server-confirmed offset on same upload resource', async () => {
        const res = await page.evaluate(async () => {
          const size = 15 * 1024 * 1024;
          const file = window.makeSyntheticFile('resume-15m.pdf', size, 44);
          const first = await window.qualifyUpload({
            file,
            draftId: 'draft-resume',
            interruptAfterBytes: 6 * 1024 * 1024,
          });
          if (first.stage !== 'interrupted') {
            return { firstStage: first.stage, error: first.error };
          }
          const resumed = await first.resume();
          if (resumed.stage !== 'tus_success') {
            return {
              firstStage: first.stage,
              resumedStage: resumed.stage,
              error: resumed.error,
            };
          }
          const compRes = await fetch('/qualify/complete', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              upload_id: resumed.signMeta.upload_id,
              draft_id: 'draft-resume',
            }),
          });
          const compBody = await compRes.json();
          return {
            uploadId: resumed.signMeta.upload_id,
            firstStage: first.stage,
            interruptedAt: first.bytesUploaded,
            firstUploadUrl: first.uploadUrl,
            firstFingerprint: first.fingerprint,
            resumedStage: resumed.stage,
            resumedUploadUrl: resumed.uploadUrl,
            resumedPreviousUrl: resumed.previousUploadUrl,
            resumedFromOffset: resumed.resumedFromOffset,
            headStatus: resumed.headStatus,
            resumedLastOffset: resumed.offsets[resumed.offsets.length - 1],
            compStatus: compRes.status,
            actualSize: compBody.actual_size,
          };
        });
        console.log('Resume result:', res);
        assert.equal(res.firstStage, 'interrupted');
        assert.equal(res.resumedStage, 'tus_success');
        assert.ok(res.interruptedAt >= 6 * 1024 * 1024 && res.interruptedAt < 15 * 1024 * 1024);
        assert.ok(res.firstUploadUrl, 'expected non-empty uploadUrl on interrupted upload');
        assert.equal(res.resumedPreviousUrl, res.firstUploadUrl, 'resume must use the same upload resource');
        assert.equal(res.resumedUploadUrl, res.firstUploadUrl, 'completed upload must match the same upload resource');
        assert.equal(res.resumedFromOffset, res.interruptedAt, 'HEAD Upload-Offset must match interrupted confirmed offset');
        assert.equal(res.resumedLastOffset, 15 * 1024 * 1024);
        assert.equal(res.compStatus, 200);
        assert.equal(res.actualSize, 15 * 1024 * 1024);
        assert.ok(res.firstFingerprint.includes(res.uploadId), 'fingerprint must be scoped to upload_id');
      });
    }

    if (shouldRunCase(6)) {
      await t.test('6. Missing, invalid, and wrong-path signed credentials rejected', async () => {
        const signRes = await fetch(`${baseUrl}/qualify/sign`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            draft_id: 'draft-auth',
            filename: 'auth.pdf',
            size_bytes: 1024,
          }),
        });
        const sign = await signRes.json();

        const results = await page.evaluate(async (s) => {
          const b64 = (str) => btoa(unescape(encodeURIComponent(str)));
          const attempt = async (headers, objectName) => {
            const meta = [
              `bucketName ${b64(s.bucket)}`,
              `objectName ${b64(objectName)}`,
              `contentType ${b64('application/pdf')}`,
            ].join(',');
            const resp = await fetch(s.endpoint, {
              method: 'POST',
              headers: {
                'Tus-Resumable': '1.0.0',
                'Upload-Length': '1024',
                'Upload-Metadata': meta,
                ...headers,
              },
            });
            return resp.status;
          };
          return {
            missing: await attempt({}, s.object_key),
            invalid: await attempt({ 'x-signature': 'invalid.token.value' }, s.object_key),
            wrongPath: await attempt({ 'x-signature': s.token }, s.object_key + '-wrong'),
          };
        }, sign);
        console.log('Auth rejection statuses:', results);
        assert.ok(results.missing >= 400 && results.missing < 500);
        assert.ok(results.invalid >= 400 && results.invalid < 500);
        assert.ok(results.wrongPath >= 400 && results.wrongPath < 500);
      });
    }

    if (shouldRunCase(7)) {
      await t.test('7. Overwrite/x-upsert=true and replay behavior', async () => {
        const res = await page.evaluate(async () => {
          const file1 = window.makeSyntheticFile('immutable.pdf', 1024, 55);
          const up1 = await window.qualifyUpload({ file: file1, draftId: 'draft-imm' });
          if (up1.stage !== 'tus_success') return { step: 'up1', stage: up1.stage, error: up1.error };

          const comp1 = await fetch('/qualify/complete', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              upload_id: up1.signMeta.upload_id,
              draft_id: 'draft-imm',
            }),
          });

          const file2 = window.makeSyntheticFile('overwrite.pdf', 2048, 56);
          const up2 = await up1.attemptWithSameToken({ 'x-upsert': 'true' }, file2);

          const compDup = await fetch('/qualify/complete', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              upload_id: up1.signMeta.upload_id,
              draft_id: 'draft-imm',
            }),
          });

          const compCross = await fetch('/qualify/complete', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              upload_id: up1.signMeta.upload_id,
              draft_id: 'draft-other',
            }),
          });

          const headRes = await fetch('/qualify/head', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ object_key: up1.signMeta.object_key }),
          });

          return {
            comp1Status: comp1.status,
            overwriteStage: up2.stage,
            overwriteStatus: up2.status,
            overwriteError: up2.error || null,
            compDupStatus: compDup.status,
            compCrossStatus: compCross.status,
            head: await headRes.json(),
          };
        });
        console.log('Overwrite/replay/duplicate/cross-draft:', res);
        assert.equal(res.comp1Status, 200);
        assert.equal(res.overwriteStage, 'tus_error');
        assert.equal(res.overwriteStatus, 409);
        assert.equal(res.compDupStatus, 409);
        assert.equal(res.compCrossStatus, 403);
        assert.equal(res.head.size_bytes, 1024);
      });
    }

    if (shouldRunCase(8)) {
      await t.test('8. Actual size/checksum mismatches against recorded expectations and revoked authorization rejected', async () => {
        const res = await page.evaluate(async () => {
          // 8a. Actual uploaded size (1024) differs from recorded signing expectation (2048) -> 422.
          const fileActualSmall = window.makeSyntheticFile('size-mismatch.pdf', 1024, 66);
          const upSize = await window.qualifyUpload({
            file: fileActualSmall,
            draftId: 'draft-guard-size',
            overrideSignedSize: 2048,
          });
          const wrongSize = await fetch('/qualify/complete', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              upload_id: upSize.signMeta.upload_id,
              draft_id: 'draft-guard-size',
            }),
          });

          // 8b. Actual uploaded SHA-256 differs from recorded signing expectation -> 422.
          const fileActualHash = window.makeSyntheticFile('hash-mismatch.pdf', 2048, 67);
          const upHash = await window.qualifyUpload({
            file: fileActualHash,
            draftId: 'draft-guard-hash',
            overrideSignedSha256: '0'.repeat(64),
          });
          const wrongHash = await fetch('/qualify/complete', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              upload_id: upHash.signMeta.upload_id,
              draft_id: 'draft-guard-hash',
            }),
          });

          // 8c. Revoked authorization cannot publish even when object matches -> 403.
          const fileRev = window.makeSyntheticFile('revoked.pdf', 2048, 68);
          const upRev = await window.qualifyUpload({ file: fileRev, draftId: 'draft-guard-rev' });
          const revRes = await fetch('/qualify/revoke', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              upload_id: upRev.signMeta.upload_id,
              draft_id: 'draft-guard-rev',
            }),
          });
          const afterRev = await fetch('/qualify/complete', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              upload_id: upRev.signMeta.upload_id,
              draft_id: 'draft-guard-rev',
            }),
          });

          return {
            wrongSizeStatus: wrongSize.status,
            wrongHashStatus: wrongHash.status,
            revStatus: revRes.status,
            afterRevStatus: afterRev.status,
          };
        });
        console.log('Guards result:', res);
        assert.equal(res.wrongSizeStatus, 422);
        assert.equal(res.wrongHashStatus, 422);
        assert.equal(res.revStatus, 200);
        assert.equal(res.afterRevStatus, 403);
      });
    }

    if (shouldRunCase(10)) {
      await t.test('10. Concurrent reuse of one signed token before publication', async () => {
        const res = await page.evaluate(async () => {
          const f1 = window.makeSyntheticFile('conc-1.pdf', 1024, 71);
          const f2 = window.makeSyntheticFile('conc-2.pdf', 2048, 72);
          return await window.qualifyConcurrentTokenReuse({ file1: f1, file2: f2, draftId: 'draft-concurrent' });
        });
        console.log('Concurrent token reuse result:', res);
        assert.equal(res.comp1Status, 200);
        assert.equal(res.comp2Status, 409);
        assert.equal(res.up2.stage, 'tus_error');
        assert.equal(res.up2.status, 409);
        assert.equal(res.head.size_bytes, 1024);
      });
    }

    if (shouldRunCase(9)) {
      await t.test('9. Cleanup all qualification objects and verify zero remaining', async () => {
        const cleanupRes = await fetch(`${baseUrl}/qualify/cleanup`, { method: 'POST' });
        const cleanupBody = await cleanupRes.json();
        console.log('Cleanup result:', cleanupBody);
        assert.equal(cleanupRes.status, 200);
        assert.equal(cleanupBody.remaining_count, 0);
      });
    }
  } finally {
    if (browser) await browser.close();
    await stopChildProcess(proc);
    fs.rmSync(tmpDir, { recursive: true, force: true });
    if (stderrBuf) {
      console.log('qualify-uploads stderr:\n' + stderrBuf);
    }
  }
});
