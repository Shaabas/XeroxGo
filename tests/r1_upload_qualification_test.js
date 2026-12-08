const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const net = require('node:net');
const path = require('node:path');
const { spawn, execFileSync } = require('node:child_process');
const os = require('node:os');
const { chromium } = require('../frontend/node_modules/playwright-core');

const REPO_ROOT = path.resolve(__dirname, '..');
const BACKEND_DIR = path.join(REPO_ROOT, 'cloud-backend');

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

    // Helper executed in browser page to build synthetic File of exact byte size.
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

    await t.test('1. 49,999,999 bytes accepted and verified', async () => {
      const res = await page.evaluate(async () => {
        const file = window.makeSyntheticFile('49999999.pdf', 49_999_999, 11);
        const up = await window.qualifyUpload({ file, draftId: 'draft-49m' });
        if (up.stage !== 'tus_success') return up;
        const compRes = await fetch('/qualify/complete', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            upload_id: up.signBody.upload_id,
            draft_id: 'draft-49m',
            expected_size: 49_999_999,
            expected_sha256: up.sha256,
          }),
        });
        return { up, compStatus: compRes.status, compBody: await compRes.json() };
      });
      assert.equal(res.up.stage, 'tus_success', JSON.stringify(res));
      assert.equal(res.compStatus, 200);
      assert.equal(res.compBody.actual_size, 49_999_999);
      console.log('49,999,999 bytes offsets:', res.up.offsets);
    });

    await t.test('2. 50,000,000 bytes accepted and verified', async () => {
      const res = await page.evaluate(async () => {
        const file = window.makeSyntheticFile('50000000.pdf', 50_000_000, 22);
        const up = await window.qualifyUpload({ file, draftId: 'draft-50m' });
        if (up.stage !== 'tus_success') return up;
        const compRes = await fetch('/qualify/complete', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            upload_id: up.signBody.upload_id,
            draft_id: 'draft-50m',
            expected_size: 50_000_000,
            expected_sha256: up.sha256,
          }),
        });
        return { up, compStatus: compRes.status, compBody: await compRes.json() };
      });
      assert.equal(res.up.stage, 'tus_success', JSON.stringify(res));
      assert.equal(res.compStatus, 200);
      assert.equal(res.compBody.actual_size, 50_000_000);
      console.log('50,000,000 bytes offsets:', res.up.offsets);
    });

    await t.test('3. 50,000,001 bytes rejected by app admission and storage enforcement', async () => {
      // App admission check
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

      // Storage enforcement check: sign a valid 1-byte key, then try TUS POST with Upload-Length: 50000001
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
      assert.ok(storageStatus.status === 413 || storageStatus.status === 400 || storageStatus.status === 422,
        `expected storage rejection for 50,000,001 bytes, got ${storageStatus.status}: ${storageStatus.text}`);
    });

    await t.test('4. Three independent 40 MB documents uploaded (max 2 simultaneous)', async () => {
      const runOne = (idx, seed) => page.evaluate(async ({ idx, seed }) => {
        const size = 40 * 1024 * 1024;
        const file = window.makeSyntheticFile(`40mb-${idx}.pdf`, size, seed);
        const up = await window.qualifyUpload({ file, draftId: `draft-40m-${idx}` });
        if (up.stage !== 'tus_success') return up;
        const compRes = await fetch('/qualify/complete', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            upload_id: up.signBody.upload_id,
            draft_id: `draft-40m-${idx}`,
            expected_size: size,
            expected_sha256: up.sha256,
          }),
        });
        return { stage: up.stage, compStatus: compRes.status, actualSize: (await compRes.json()).actual_size };
      }, { idx, seed });

      const [r1, r2] = await Promise.all([runOne(1, 31), runOne(2, 32)]);
      assert.equal(r1.compStatus, 200);
      assert.equal(r2.compStatus, 200);
      const r3 = await runOne(3, 33);
      assert.equal(r3.compStatus, 200);
    });

    await t.test('5. Interrupted upload resumes from confirmed offset', async () => {
      const res = await page.evaluate(async () => {
        const size = 15 * 1024 * 1024;
        const file = window.makeSyntheticFile('resume-15m.pdf', size, 44);
        const first = await window.qualifyUpload({
          file,
          draftId: 'draft-resume',
          interruptAfterBytes: 6 * 1024 * 1024,
        });
        if (first.stage !== 'interrupted') return { step: 'first', first };
        const resumed = await first.resume();
        if (resumed.stage !== 'tus_success') return { step: 'resume', first, resumed };
        const compRes = await fetch('/qualify/complete', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            upload_id: resumed.signBody.upload_id,
            draft_id: 'draft-resume',
            expected_size: size,
            expected_sha256: resumed.sha256,
          }),
        });
        return {
          firstStage: first.stage,
          interruptedAt: first.bytesUploaded,
          firstOffsets: first.offsets,
          resumedOffsets: resumed.offsets,
          compStatus: compRes.status,
          compBody: await compRes.json(),
        };
      });
      console.log('Resume result:', {
        firstStage: res.firstStage,
        interruptedAt: res.interruptedAt,
        firstOffsetsCount: res.firstOffsets && res.firstOffsets.length,
        resumedFirstOffset: res.resumedOffsets && res.resumedOffsets[0],
        resumedLastOffset: res.resumedOffsets && res.resumedOffsets[res.resumedOffsets.length - 1],
        compStatus: res.compStatus,
        actualSize: res.compBody && res.compBody.actual_size,
      });
      assert.equal(res.firstStage, 'interrupted');
      assert.ok(res.interruptedAt >= 6 * 1024 * 1024 && res.interruptedAt < 15 * 1024 * 1024);
      assert.equal(res.resumedLastOffset, 15 * 1024 * 1024);
      assert.equal(res.compStatus, 200);
      assert.equal(res.compBody.actual_size, 15 * 1024 * 1024);
    });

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

    await t.test('7. Overwrite/x-upsert=true and replay behavior', async () => {
      const res = await page.evaluate(async () => {
        const file1 = window.makeSyntheticFile('immutable.pdf', 1024, 55);
        const up1 = await window.qualifyUpload({ file: file1, draftId: 'draft-imm' });
        if (up1.stage !== 'tus_success') return { step: 'up1', up1 };

        const comp1 = await fetch('/qualify/complete', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            upload_id: up1.signBody.upload_id,
            draft_id: 'draft-imm',
            expected_size: 1024,
            expected_sha256: up1.sha256,
          }),
        });

        // Attempt client-supplied x-upsert: true full TUS upload with the same signed token & object_key
        const file2 = window.makeSyntheticFile('overwrite.pdf', 2048, 56);
        const up2 = await window.qualifyUpload({
          file: file2,
          draftId: 'draft-imm-overwrite',
          overrideToken: up1.signBody.token,
          overrideHeaders: { 'x-upsert': 'true' },
          overrideMetadata: { objectName: up1.signBody.object_key },
        });

        // Duplicate completion
        const compDup = await fetch('/qualify/complete', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            upload_id: up1.signBody.upload_id,
            draft_id: 'draft-imm',
            expected_size: 1024,
            expected_sha256: up1.sha256,
          }),
        });

        // Cross-draft completion
        const compCross = await fetch('/qualify/complete', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            upload_id: up1.signBody.upload_id,
            draft_id: 'draft-other',
            expected_size: 1024,
            expected_sha256: up1.sha256,
          }),
        });

        // Check object size via /qualify/head
        const headRes = await fetch('/qualify/head', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ object_key: up1.signBody.object_key }),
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
      assert.equal(res.compDupStatus, 409);
      assert.equal(res.compCrossStatus, 403);
      assert.equal(res.head.size_bytes, 1024);
    });

    await t.test('8. Revoked authorization and size/checksum mismatches rejected', async () => {
      const res = await page.evaluate(async () => {
        const file = window.makeSyntheticFile('guards.pdf', 2048, 66);
        const up = await window.qualifyUpload({ file, draftId: 'draft-guard' });
        if (up.stage !== 'tus_success') return { step: 'up', up };

        const wrongSize = await fetch('/qualify/complete', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            upload_id: up.signBody.upload_id,
            draft_id: 'draft-guard',
            expected_size: 1024,
            expected_sha256: up.sha256,
          }),
        });

        const wrongHash = await fetch('/qualify/complete', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            upload_id: up.signBody.upload_id,
            draft_id: 'draft-guard',
            expected_size: 2048,
            expected_sha256: '0'.repeat(64),
          }),
        });

        const revRes = await fetch('/qualify/revoke', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            upload_id: up.signBody.upload_id,
            draft_id: 'draft-guard',
          }),
        });

        const afterRev = await fetch('/qualify/complete', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            upload_id: up.signBody.upload_id,
            draft_id: 'draft-guard',
            expected_size: 2048,
            expected_sha256: up.sha256,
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

    await t.test('9. Cleanup all qualification objects and verify zero remaining', async () => {
      const cleanupRes = await fetch(`${baseUrl}/qualify/cleanup`, { method: 'POST' });
      const cleanupBody = await cleanupRes.json();
      console.log('Cleanup result:', cleanupBody);
      assert.equal(cleanupRes.status, 200);
      assert.equal(cleanupBody.remaining_count, 0);
    });
  } finally {
    if (browser) await browser.close();
    await stopChildProcess(proc);
    fs.rmSync(tmpDir, { recursive: true, force: true });
    if (stderrBuf) {
      console.log('qualify-uploads stderr:\n' + stderrBuf);
    }
  }
});
