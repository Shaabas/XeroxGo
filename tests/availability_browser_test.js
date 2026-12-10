const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const http = require('node:http');
const net = require('node:net');
const os = require('node:os');
const path = require('node:path');
const { spawn, execFileSync } = require('node:child_process');
const { chromium } = require('../frontend/node_modules/playwright-core');

const REPO_ROOT = path.resolve(__dirname, '..');
const FRONTEND_DIR = path.join(REPO_ROOT, 'frontend');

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

function buildIsolatedBackendEnv({ tmpDir, dbPath, jobsDir }) {
  const env = {
    PATH: process.env.PATH || '/usr/local/bin:/usr/bin:/bin',
    HOME: tmpDir,
    TMPDIR: tmpDir,
    XEROXGO_CLOUD_DB: dbPath,
    XEROXGO_JOBS_DIR: jobsDir,
    XEROXGO_DEV_MODE: '1',
    XEROXGO_ADMIN_USER: 'admin',
    XEROXGO_ADMIN_PASSWORD: 'AdminStrongPassword!1',
  };
  if (process.env.GOPATH) env.GOPATH = process.env.GOPATH;
  if (process.env.GOMODCACHE) env.GOMODCACHE = process.env.GOMODCACHE;
  if (process.env.GOCACHE) env.GOCACHE = process.env.GOCACHE;
  if (!env.GOPATH && process.env.HOME) {
    env.GOPATH = path.join(process.env.HOME, 'go');
  }
  return env;
}

function stopChildProcess(proc, timeoutMs = 3000) {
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

function contentTypeFor(filePath) {
  if (filePath.endsWith('.html')) return 'text/html; charset=utf-8';
  if (filePath.endsWith('.js') || filePath.endsWith('.mjs')) return 'application/javascript; charset=utf-8';
  if (filePath.endsWith('.css')) return 'text/css; charset=utf-8';
  if (filePath.endsWith('.png')) return 'image/png';
  if (filePath.endsWith('.svg')) return 'image/svg+xml';
  if (filePath.endsWith('.json')) return 'application/json; charset=utf-8';
  if (filePath.endsWith('.ico')) return 'image/x-icon';
  return 'application/octet-stream';
}

async function startTestStorage() {
  const objects = new Map();
  const authorization = new Map();
  let sequence = 0;
  const server = http.createServer(async (req, res) => {
    const path = new URL(req.url, 'http://localhost').pathname;
    const send = (status, body = '', headers = {}) => { res.writeHead(status, headers); res.end(body); };
    const origin = req.headers.origin || '*';
    res.setHeader('Access-Control-Allow-Origin', origin);
    res.setHeader('Access-Control-Allow-Methods', 'POST, GET, HEAD, OPTIONS');
    res.setHeader('Access-Control-Allow-Headers', req.headers['access-control-request-headers'] || '*');
    res.setHeader('Access-Control-Expose-Headers', 'Content-Range, Accept-Ranges, Content-Length');
    if (req.method === 'OPTIONS') return send(204);
    const body = [];
    for await (const chunk of req) body.push(chunk);
    const bytes = Buffer.concat(body);
    const signing = path.startsWith('/storage/v1/object/sign/');
    if (signing) {
      const key = decodeURIComponent(path.split('/').slice(6).join('/'));
      if (req.method === 'POST') {
        if (!objects.has(key)) return send(404);
        const token = String(++sequence);
        authorization.set(token, { key, expires: Date.now() + JSON.parse(bytes).expiresIn * 1000 });
        return send(200, JSON.stringify({ signedURL: path + '?token=' + token }), { 'Content-Type': 'application/json' });
      }
      const grant = authorization.get(new URL(req.url, 'http://localhost').searchParams.get('token'));
      if (!grant || grant.key !== key || grant.expires <= Date.now()) return send(403);
      const pdf = objects.get(key);
      if (!pdf) return send(404);
      const headers = { 'Content-Type': 'application/pdf', 'Accept-Ranges': 'bytes' };
      const range = /^bytes=(\d+)-(\d+)$/.exec(req.headers.range || '');
      if (range) {
        const start = Number(range[1]);
        const end = Math.min(pdf.length - 1, Number(range[2]));
        if (start > end) return send(416);
        return send(206, pdf.subarray(start, end + 1), { ...headers, 'Content-Range': 'bytes ' + start + '-' + end + '/' + pdf.length });
      }
      return send(200, pdf, { ...headers, 'Content-Length': pdf.length });
    }
    if (path.startsWith('/storage/v1/object/list/')) return send(200, '[]', { 'Content-Type': 'application/json' });
    const objectPath = /^\/storage\/v1\/object\/[^/]+\/(.+)$/.exec(path);
    if (!objectPath) return send(404);
    const key = decodeURIComponent(objectPath[1]);
    if (req.method === 'POST') { if (objects.has(key)) return send(409); objects.set(key, bytes); return send(200, '{}'); }
    if (req.method === 'DELETE') { objects.delete(key); return send(200, '{}'); }
    const stored = objects.get(key);
    if (!stored) return send(404);
    send(200, req.method === 'HEAD' ? '' : stored, { 'Content-Type': 'application/pdf', 'Content-Length': stored.length });
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  return { server, origin: 'http://127.0.0.1:' + server.address().port, expireViews: () => authorization.clear() };
}

function createMinimalValidPDFBuffer() {
  const objects = [
    '1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n',
    '2 0 obj\n<< /Type /Pages /Kids [3 0 R 5 0 R] /Count 2 >>\nendobj\n',
    '3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents 4 0 R >>\nendobj\n',
    '4 0 obj\n<< /Length 0 >>\nstream\n\nendstream\nendobj\n',
    '5 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents 4 0 R >>\nendobj\n',
  ];
  let pdf = '%PDF-1.4\n';
  const offsets = [0];
  for (const obj of objects) {
    offsets.push(Buffer.byteLength(pdf, 'utf8'));
    pdf += obj;
  }
  const xrefOffset = Buffer.byteLength(pdf, 'utf8');
  pdf += `xref\n0 ${objects.length + 1}\n`;
  pdf += '0000000000 65535 f \n';
  for (let i = 1; i < offsets.length; i++) {
    pdf += String(offsets[i]).padStart(10, '0') + ' 00000 n \n';
  }
  pdf += `trailer\n<< /Size ${objects.length + 1} /Root 1 0 R >>\nstartxref\n${xrefOffset}\n%%EOF\n`;
  return Buffer.from(pdf, 'utf8');
}

function makeHealthPayload({ calibrated = true, fault = false, inventorySeq = 1 } = {}) {
  const nowIso = new Date().toISOString();
  return {
    online: !fault,
    state: fault ? 'ERROR' : 'IDLE',
    evaluated_health: fault ? 'FAULT' : 'HEALTHY',
    native_ipp_admission: 'ACCEPTING',
    local_cups_admission: 'ACCEPTING',
    paper_tray_status: 'OK',
    estimated_sheets: 50,
    configured_tray_capacity: 150,
    inventory_calibrated: calibrated,
    inventory_seq: inventorySeq,
    execution_safe: !fault,
    paper_jam: fault,
    toner_level_known: true,
    toner_level_percent: 90,
    drum_life_known: true,
    drum_life_percent: 95,
    evidence_freshness: {
      cups: { available: true, fresh: true, observed_at: nowIso },
      native_ipp: { available: true, fresh: true, observed_at: nowIso },
      snmp: { available: true, fresh: true, observed_at: nowIso },
    },
    updated_at: nowIso,
  };
}

function connectKioskWebSocket(backendPort, kioskId) {
  return new Promise((resolve, reject) => {
    const ws = new WebSocket(
      `ws://127.0.0.1:${backendPort}/ws?kiosk_id=${encodeURIComponent(kioskId)}&token=dev_kiosk_secret_32_bytes_long_1234`
    );
    const timer = setTimeout(() => {
      try { ws.close(); } catch (_) {}
      reject(new Error(`Timed out connecting kiosk WebSocket for ${kioskId}`));
    }, 5000);
    ws.addEventListener('open', () => {
      clearTimeout(timer);
      resolve(ws);
    });
    ws.addEventListener('error', (err) => {
      clearTimeout(timer);
      reject(new Error(`Kiosk WebSocket error for ${kioskId}: ${err.message || 'unknown'}`));
    });
  });
}

async function waitForBackendAvailability(backendPort, kioskId, predicate, timeoutMs = 5000) {
  const deadline = Date.now() + timeoutMs;
  let last = null;
  while (Date.now() < deadline) {
    const resp = await fetch(`http://127.0.0.1:${backendPort}/api/k/${encodeURIComponent(kioskId)}/availability`);
    last = { status: resp.status, body: await resp.json() };
    if (predicate(last)) return last;
    await new Promise((r) => setTimeout(r, 50));
  }
  throw new Error(`Timed out waiting for backend availability for ${kioskId}, last=${JSON.stringify(last)}`);
}

function startStaticAndAPIProxy(backendPort) {
  return new Promise((resolve, reject) => {
    const server = http.createServer((req, res) => {
      const urlPath = (req.url || '/').split('?')[0];
      if (urlPath.startsWith('/api/')) {
        const chunks = [];
        req.on('data', (c) => chunks.push(c));
        req.on('end', () => {
          const proxyReq = http.request({
            hostname: '127.0.0.1',
            port: backendPort,
            path: req.url,
            method: req.method,
            headers: {
              ...req.headers,
            },
          }, (proxyRes) => {
            res.writeHead(proxyRes.statusCode || 502, proxyRes.headers);
            proxyRes.pipe(res);
          });
          proxyReq.on('error', (err) => {
            res.writeHead(502, { 'Content-Type': 'application/json' });
            res.end(JSON.stringify({ error: err.message }));
          });
          if (chunks.length > 0) proxyReq.write(Buffer.concat(chunks));
          proxyReq.end();
        });
        return;
      }

      let rel = urlPath;
      if (rel === '/' || /^\/k\/[^/]+\/?$/.test(rel)) rel = '/index.html';

      const target = path.resolve(FRONTEND_DIR, '.' + rel);
      if (!target.startsWith(FRONTEND_DIR) || !fs.existsSync(target) || fs.statSync(target).isDirectory()) {
        res.writeHead(404);
        res.end('Not Found');
        return;
      }
      res.writeHead(200, {
        'Content-Type': contentTypeFor(target),
        'Cache-Control': 'no-cache, no-store, must-revalidate',
      });
      if (rel === '/index.html') {
        res.end(fs.readFileSync(target, 'utf8').replace('data-document-upload-origin="https://xeroxgo-cloud.onrender.com"',
          'data-document-upload-origin="http://127.0.0.1:' + backendPort + '"'));
      } else {
        fs.createReadStream(target).pipe(res);
      }
    });

    server.listen(0, '127.0.0.1', () => {
      resolve({ server, port: server.address().port });
    });
    server.on('error', reject);
  });
}

async function waitForHealthz(port, timeoutMs = 15000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      const r = await fetch(`http://127.0.0.1:${port}/healthz`);
      if (r.ok) return;
    } catch (_) {}
    await new Promise((r) => setTimeout(r, 150));
  }
  throw new Error('Timed out waiting for cloud-backend /healthz');
}

test('Availability Browser Harness — buildIsolatedBackendEnv strips external DB, storage, and XeroxGo env vars', () => {
  const prev = {
    DATABASE_URL: process.env.DATABASE_URL,
    XEROXGO_TEST_POSTGRES_URL: process.env.XEROXGO_TEST_POSTGRES_URL,
    SUPABASE_URL: process.env.SUPABASE_URL,
    SUPABASE_SERVICE_ROLE_KEY: process.env.SUPABASE_SERVICE_ROLE_KEY,
    XEROXGO_PROXY_SECRET: process.env.XEROXGO_PROXY_SECRET,
    XEROXGO_KIOSK_SECRET: process.env.XEROXGO_KIOSK_SECRET,
  };
  process.env.DATABASE_URL = 'postgres://prod-leak';
  process.env.XEROXGO_TEST_POSTGRES_URL = 'postgres://test-leak';
  process.env.SUPABASE_URL = 'https://prod.supabase.co';
  process.env.SUPABASE_SERVICE_ROLE_KEY = 'secret-role-key';
  process.env.XEROXGO_PROXY_SECRET = 'prod-proxy-secret';
  process.env.XEROXGO_KIOSK_SECRET = 'prod-kiosk-secret';

  try {
    const isolated = buildIsolatedBackendEnv({ tmpDir: '/tmp/x', dbPath: '/tmp/x/db', jobsDir: '/tmp/x/jobs' });
    assert.equal(isolated.DATABASE_URL, undefined);
    assert.equal(isolated.XEROXGO_TEST_POSTGRES_URL, undefined);
    assert.equal(isolated.SUPABASE_URL, undefined);
    assert.equal(isolated.SUPABASE_SERVICE_ROLE_KEY, undefined);
    assert.equal(isolated.XEROXGO_PROXY_SECRET, undefined);
    assert.equal(isolated.XEROXGO_KIOSK_SECRET, undefined);
    assert.equal(isolated.XEROXGO_CLOUD_DB, '/tmp/x/db');
    assert.equal(isolated.XEROXGO_JOBS_DIR, '/tmp/x/jobs');
  } finally {
    for (const [k, v] of Object.entries(prev)) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
  }
});

test('Customer Availability Lifecycle Browser Integration (Real Go Backend + WS Telemetry + Isolated SQLite)', { timeout: 90000 }, async (t) => {
  const execPath = findBrowserExecutable();
  assert.ok(execPath, 'Chromium/Chrome executable must be available for browser integration tests');

  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'xeroxgo-avail-browser-'));
  const dbPath = path.join(tmpDir, 'cloud.db');
  const jobsDir = path.join(tmpDir, 'jobs');
  const serverBinPath = path.join(tmpDir, 'xeroxgo-cloud-server');
  const samplePdfPath = path.join(tmpDir, 'sample.pdf');
  fs.mkdirSync(jobsDir, { recursive: true });
  fs.writeFileSync(samplePdfPath, createMinimalValidPDFBuffer());

  let backendProc = null;
  let proxy = null;
  let storage = null;
  let browser = null;
  let emuWs = null;
  let readyHeartbeatTimer = null;
  const stopReadyHeartbeat = () => {
    if (readyHeartbeatTimer) {
      clearInterval(readyHeartbeatTimer);
      readyHeartbeatTimer = null;
    }
  };
  const pageErrors = [];

  t.after(async () => {
    stopReadyHeartbeat();
    if (emuWs) {
      try { emuWs.close(); } catch (_) {}
    }
    if (browser) await browser.close().catch(() => {});
    if (proxy && proxy.server) {
      await new Promise((res) => proxy.server.close(() => res()));
    }
    await stopChildProcess(backendProc);
    if (storage) await new Promise(resolve => storage.server.close(resolve));
    fs.rmSync(tmpDir, { recursive: true, force: true });
  });

  execFileSync('go', ['build', '-o', serverBinPath, './cloud-backend/cmd/server'], {
    cwd: REPO_ROOT,
    stdio: 'pipe',
  });

  const backendPort = await getFreePort();
  storage = await startTestStorage();
  proxy = await startStaticAndAPIProxy(backendPort);
  const env = {
    ...buildIsolatedBackendEnv({ tmpDir, dbPath, jobsDir }),
    PORT: String(backendPort),
    XEROXGO_INDEPENDENT_UPLOADS_ENABLED: '1',
    XEROXGO_STORAGE_URL: storage.origin,
    XEROXGO_ALLOWED_ORIGINS: 'http://127.0.0.1:' + proxy.port,
    XEROXGO_STORAGE_SECRET_KEY: 'local-test-storage-key',

  };

  backendProc = spawn(serverBinPath, [], {
    cwd: REPO_ROOT,
    env,
    stdio: ['ignore', 'pipe', 'pipe'],
  });

  let backendLogs = '';
  backendProc.stdout.on('data', (d) => { backendLogs += d.toString(); });
  backendProc.stderr.on('data', (d) => { backendLogs += d.toString(); });

  try {
    await waitForHealthz(backendPort, 15000);
  } catch (err) {
    throw new Error(`${err.message}\nBackend logs:\n${backendLogs}`);
  }

  // Verify real Go backend structured availability endpoint directly
  const directAvailResp = await fetch(`http://127.0.0.1:${backendPort}/api/k/kiosk-demo/availability`);
  assert.equal(directAvailResp.status, 200);
  assert.equal(directAvailResp.headers.get('cache-control'), 'no-store');
  assert.deepEqual(await directAvailResp.json(), { available: true, code: 'READY' });

  browser = await chromium.launch({
    executablePath: execPath,
    headless: true,
    args: ['--no-sandbox', '--disable-dev-shm-usage'],
  });
  const baseUrl = `http://127.0.0.1:${proxy.port}`;

  const createTrackedPage = async () => {
    const context = await browser.newContext();
    const page = await context.newPage();
    const consoleErrors = [];
    const failedRequests = [];
    const tracedResponses = [];
    const sanitizeUrlPath = (rawUrl) => {
      try {
        const u = new URL(rawUrl);
        return u.pathname;
      } catch (_) {
        return String(rawUrl || '').split('?')[0];
      }
    };
    page.on('pageerror', (err) => {
      pageErrors.push(String(err && err.stack ? err.stack : err));
    });
    page.on('console', (msg) => {
      if (msg.type() === 'error') {
        consoleErrors.push(msg.text());
      }
    });
    page.on('requestfailed', (req) => {
      failedRequests.push({
        method: req.method(),
        path: sanitizeUrlPath(req.url()),
        error: req.failure()?.errorText || 'unknown',
      });
    });
    page.on('response', (res) => {
      const p = sanitizeUrlPath(res.url());
      if (
        p.startsWith('/api/drafts/') ||
        p.startsWith('/storage/v1/upload/') ||
        p === '/api/pricing' ||
        p.endsWith('/availability') ||
        p.startsWith('/vendor/pdf')
      ) {
        tracedResponses.push({
          method: res.request().method(),
          path: p,
          status: res.status(),
        });
      }
    });
    return { context, page, consoleErrors, failedRequests, tracedResponses };
  };

  const collectFailureDiagnostics = async ({ page, kioskId, consoleErrors, failedRequests, tracedResponses }) => {
    const domState = await page.evaluate(() => {
      const docCards = Array.from(document.querySelectorAll('.doc-card')).map((el) => el.textContent?.trim() || '');
      const cartAlert = document.getElementById('cart-alert')?.textContent?.trim() || '';
      const cartTotal = document.getElementById('cart-total-amount')?.textContent?.trim() || '';
      const btn = document.getElementById('btn-review-order');
      return {
        docCards,
        cartAlert,
        cartTotal,
        reviewBtnDisabled: btn ? btn.disabled : null,
        pdfjsInitialized: Boolean(window.pdfjsLib),
      };
    }).catch((e) => ({ evalError: e.message }));

    let backendAvail = null;
    try {
      const r = await fetch(`http://127.0.0.1:${backendPort}/api/k/${encodeURIComponent(kioskId)}/availability`);
      backendAvail = { status: r.status, body: await r.json().catch(() => null) };
    } catch (e) {
      backendAvail = { error: e.message };
    }

    return JSON.stringify({
      domState,
      backendAvail,
      consoleErrors: consoleErrors.slice(-20),
      failedRequests: failedRequests.slice(-20),
      tracedResponses: tracedResponses.slice(-30),
      backendLogsTail: backendLogs.slice(-2000),
    }, null, 2);
  };

  // 1. Canonical kiosk selection: /, /k/kiosk-demo, /k/kiosk-emu
  for (const [route, expectedKiosk] of [
    ['/', 'kiosk-demo'],
    ['/k/kiosk-demo', 'kiosk-demo'],
    ['/k/kiosk-emu', 'kiosk-emu'],
  ]) {
    const { context, page } = await createTrackedPage();
    const seenUrls = [];
    page.on('request', (req) => {
      if (req.url().includes('/availability')) {
        seenUrls.push(req.url());
      }
    });
    await page.goto(`${baseUrl}${route}`, { waitUntil: 'domcontentloaded' });
    await page.waitForSelector('#availability-barrier.hidden', { state: 'attached', timeout: 10000 });
    assert.ok(
      seenUrls.some((u) => u.endsWith(`/api/k/${expectedKiosk}/availability`)),
      `Route ${route} must query /api/k/${expectedKiosk}/availability, saw: ${JSON.stringify(seenUrls)}`
    );
    await context.close();
  }

  // 2. Genuine backend-driven readiness transition over WebSocket (kiosk-emu):
  //    PAPER_UNKNOWN -> automatic barrier recovery when healthy telemetry arrives -> PRINTER_ERROR fault mid-draft
  {
    emuWs = await connectKioskWebSocket(backendPort, 'kiosk-emu');
    emuWs.send(JSON.stringify({ type: 'health', health: makeHealthPayload({ calibrated: false, inventorySeq: 1 }) }));
    await waitForBackendAvailability(backendPort, 'kiosk-emu', (r) => r.status === 200 && r.body.available === false && r.body.code === 'PAPER_UNKNOWN');

    const { context, page, consoleErrors, failedRequests, tracedResponses } = await createTrackedPage();
    await page.goto(`${baseUrl}/k/kiosk-emu`, { waitUntil: 'domcontentloaded' });
    await page.waitForSelector('#availability-retry-btn:not(.hidden)', { timeout: 10000 });
    assert.equal(
      await page.locator('#availability-barrier').evaluate((el) => el.classList.contains('hidden')),
      false,
      'Empty session with genuine backend PAPER_UNKNOWN must show barrier'
    );

    // Transition real backend to READY over WebSocket and verify automatic recovery via 5s poll.
    // Keep sending fresh healthy heartbeats every 2s so the 6s telemetry freshness window does not
    // expire during file upload/rendering on slower CI runners, then stop before injecting PRINTER_ERROR.
    const nextReadyResp = page.waitForResponse(
      (res) => res.url().endsWith('/api/k/kiosk-emu/availability') && res.status() === 200,
      { timeout: 10000 }
    );
    const sendReadyHealth = () => {
      if (emuWs && emuWs.readyState === WebSocket.OPEN) {
        emuWs.send(JSON.stringify({ type: 'health', health: makeHealthPayload({ calibrated: true, inventorySeq: 2 }) }));
      }
    };
    sendReadyHealth();
    readyHeartbeatTimer = setInterval(sendReadyHealth, 2000);
    try {
      await waitForBackendAvailability(backendPort, 'kiosk-emu', (r) => r.status === 200 && r.body.available === true && r.body.code === 'READY');
      await nextReadyResp;
      await page.waitForSelector('#availability-barrier.hidden', { state: 'attached', timeout: 10000 });

      // Upload a document while genuinely READY
      await page.setInputFiles('#file-input', samplePdfPath);
      await page.waitForSelector('.doc-card', { timeout: 10000 });
      try {
        await page.waitForFunction(() => {
          const btn = document.getElementById('btn-review-order');
          return btn && !btn.disabled;
        }, undefined, { timeout: 10000 });
      } catch (err) {
        const diag = await collectFailureDiagnostics({ page, kioskId: 'kiosk-emu', consoleErrors, failedRequests, tracedResponses });
        throw new Error(`${err.message}\nFailure diagnostics:\n${diag}`);
      }
    } finally {
      stopReadyHeartbeat();
    }

    // Trigger genuine hardware fault over WebSocket -> real backend returns 200 PRINTER_ERROR
    emuWs.send(JSON.stringify({ type: 'health', health: makeHealthPayload({ calibrated: true, fault: true, inventorySeq: 3 }) }));
    await waitForBackendAvailability(backendPort, 'kiosk-emu', (r) => r.status === 200 && r.body.available === false && r.body.code === 'PRINTER_ERROR');
    await page.waitForSelector('#availability-status-banner:not(.hidden)', { timeout: 10000 });
    assert.equal(await page.locator('#availability-barrier').evaluate((el) => el.classList.contains('hidden')), true);
    assert.equal(await page.locator('#btn-review-order').isDisabled(), true);

    await context.close();
    emuWs.close();
    emuWs = null;
  }

  // 3. Active settings network failure, preview during unavailability, document/settings preservation,
  //    submission disabled when UNKNOWN, single-flight upload during availability loss, authoritative rejection,
  //    and real order submission + independent order polling during hardware fault
  {
    const { context, page } = await createTrackedPage();
    let availMode = 'ready';
    let uploadMode = 'real';
    let uploadRequests = 0;

    await page.route('**/api/k/kiosk-demo/availability', async (route) => {
      if (availMode === 'network_error') {
        await route.abort('failed');
      } else if (availMode === 'paper_unknown') {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          headers: { 'Cache-Control': 'no-store' },
          body: JSON.stringify({ available: false, code: 'PAPER_UNKNOWN' }),
        });
      } else if (availMode === 'service_unavailable') {
        await route.fulfill({
          status: 503,
          contentType: 'application/json',
          headers: { 'Cache-Control': 'no-store' },
          body: JSON.stringify({ available: false, code: 'SERVICE_UNAVAILABLE' }),
        });
      } else if (availMode === 'hang') {
        await new Promise((r) => setTimeout(r, 1500));
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          headers: { 'Cache-Control': 'no-store' },
          body: JSON.stringify({ available: true, code: 'READY' }),
        });
      } else {
        await route.continue();
      }
    });

    await page.route('**/api/drafts/submissions', async (route) => {
      uploadRequests += 1;
      if (uploadMode === 'reject_409') {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({ state: 'FAILED', error: 'Kiosk paper supply is uncalibrated', code: 'PAPER_UNKNOWN' }),
        });
      } else if (uploadMode === 'slow_then_real') {
        availMode = 'service_unavailable';
        await new Promise((r) => setTimeout(r, 300));
        await route.continue();
      } else {
        await route.continue();
      }
    });

    await page.goto(`${baseUrl}/k/kiosk-demo`, { waitUntil: 'domcontentloaded' });
    await page.waitForSelector('#availability-barrier.hidden', { state: 'attached', timeout: 10000 });

    // Lose the successful direct response after the backend has persisted the original.
    let directUploads = 0;
    const grantHeaders = [];
    await page.route('**/api/document-upload', async route => {
      if (route.request().method() !== 'POST') return route.continue();
      directUploads++;
      grantHeaders.push(route.request().headers().authorization);
      if (directUploads === 1) return route.fulfill({ status: 429, headers: { 'Retry-After': '1' } });
      const response = await route.fetch({ maxRetries: 0 });
      assert.equal(response.status(), 202);
      await route.abort();
    });
    const viewGrant = page.waitForResponse(response =>
      /\/api\/drafts\/documents\/doc_[a-f0-9]+$/.test(response.url()) && response.status() === 200 &&
      response.json().then(body => body.state === 'VERIFIED_SOURCE'));
    // Upload PDF while READY
    await page.setInputFiles('#file-input', samplePdfPath);
    await page.waitForSelector('.doc-card', { timeout: 10000 });
    await page.waitForFunction(() => {
      const btn = document.getElementById('btn-review-order');
      return btn && !btn.disabled;
    }, undefined, { timeout: 10000 });

    assert.equal(directUploads, 2, 'one capacity retry and one accepted upload');
    assert.equal(grantHeaders[0], grantHeaders[1], 'capacity retry must reuse the grant');
    const grantResponse = await viewGrant;
    const grant = await grantResponse.json();
    const rangeStatus = url => page.evaluate(async url => {
      const response = await fetch(url, { headers: { Range: 'bytes=0-7' } });
      return response.status;
    }, url);
    assert.equal(await rangeStatus(grant.source_pdf_url), 206);
    storage.expireViews();
    assert.equal(await rangeStatus(grant.source_pdf_url), 403);
    let renewalRequests = 0;
    let releaseRenewal;
    let renewalStarted;
    const renewing = new Promise(resolve => { renewalStarted = resolve; });
    const release = new Promise(resolve => { releaseRenewal = resolve; });
    const statusURL = grantResponse.url();
    const renewalRoute = async route => {
      renewalRequests++;
      renewalStarted();
      await release;
      await route.continue();
    };
    await page.route(statusURL, renewalRoute);
    await page.evaluate(expiresAt => {
      const dateNow = Date.now;
      Date.now = () => expiresAt + 1000;
      window.restorePreviewClock = () => { Date.now = dateNow; };
    }, Date.parse(grant.source_pdf_expires_at));
    const newView = page.waitForResponse(response =>
      response.url().startsWith(storage.origin + '/storage/v1/object/sign/') && response.status() === 200);
    try {
      await page.click('.doc-card .btn-doc-edit');
      await page.waitForSelector('#view-settings.active-view', { timeout: 5000 });
      await renewing;
      await page.evaluate(() => {
        document.querySelector('#btn-sheet-right').click();
        document.querySelector('#btn-orient-portrait').click();
        document.querySelector('#btn-sheet-left').click();
        document.querySelector('#btn-orient-landscape').click();
        document.querySelector('#btn-sheet-right').click();
      });
    } finally {
      await page.evaluate(() => window.restorePreviewClock());
      releaseRenewal();
    }
    await newView;
    await page.waitForFunction(() => {
      const canvas = document.querySelector('#preview-canvas');
      return canvas.title === 'Single-sided sheet' && canvas.width > canvas.height &&
        document.querySelector('#preview-sheet-indicator').textContent === 'Sheet 2 of 2';
    });
    assert.equal(renewalRequests, 1, 'rapid navigation must share one portal-initiated renewal');
    await page.unroute(statusURL, renewalRoute);
    availMode = 'network_error';
    await page.click('#btn-copies-plus');
    const copiesText = await page.locator('#copies-count-display').textContent();
    assert.equal(copiesText.trim(), '2', 'Settings interaction must work without disruption');

    // Preview canvas & sheet indicator inside unified settings/preview view work during printer unavailability
    availMode = 'paper_unknown';
    await page.waitForSelector('#preview-canvas', { state: 'visible', timeout: 5000 });
    const sheetIndicator = await page.locator('#preview-sheet-indicator').textContent();
    assert.ok(sheetIndicator && sheetIndicator.toLowerCase().includes('sheet'), `Preview sheet indicator must remain active during unavailability, got: ${sheetIndicator}`);
    assert.equal(await page.locator('#availability-barrier').evaluate((el) => el.classList.contains('hidden')), true);

    await page.click('#btn-save-doc-settings');
    await page.waitForSelector('#view-cart.active-view', { timeout: 5000 });
    assert.equal(await page.locator('#availability-barrier').evaluate((el) => el.classList.contains('hidden')), true);

    // Verify document and 2-copy setting preserved
    assert.equal(await page.locator('.doc-card').count(), 1);
    assert.ok((await page.locator('.doc-card').textContent()).includes('2 copies'));

    // Submission disabled while readiness is UNKNOWN (visibility restore invalidates cached readiness)
    availMode = 'hang';
    await page.evaluate(() => {
      Object.defineProperty(document, 'hidden', { configurable: true, get: () => true });
      document.dispatchEvent(new Event('visibilitychange'));
      Object.defineProperty(document, 'hidden', { configurable: true, get: () => false });
      document.dispatchEvent(new Event('visibilitychange'));
    });
    assert.equal(await page.locator('#btn-review-order').isDisabled(), true, 'Place Order must be disabled while readiness is UNKNOWN');

    // Wait for hang -> READY recovery
    availMode = 'ready';
    await page.waitForFunction(() => {
      const btn = document.getElementById('btn-review-order');
      return btn && !btn.disabled;
    }, undefined, { timeout: 10000 });

    // Authoritative backend rejection retains document in page
    uploadMode = 'reject_409';
    const rejRespPromise = page.waitForResponse((res) => res.url().endsWith('/api/drafts/submissions'));
    await page.click('#btn-review-order');
    await rejRespPromise;
    await page.waitForSelector('#cart-alert:not(.hidden)', { timeout: 5000 });
    assert.equal(await page.locator('.doc-card').count(), 1, 'Authoritative backend rejection must retain document');

    // Real order submission with concurrent availability drop: single-flight (exactly 1 upload) + real PIN creation
    uploadRequests = 0;
    uploadMode = 'slow_then_real';
    const uploadRespPromise = page.waitForResponse((res) => res.url().endsWith('/api/drafts/submissions'));
    await page.click('#btn-review-order');
    // Attempt rapid duplicate click while in-flight
    await page.evaluate(() => {
      const btn = document.getElementById('btn-review-order');
      if (btn) btn.click();
    });

    const uploadResp = await uploadRespPromise;
    const uploadStatus = uploadResp.status();
    const uploadBodyText = await uploadResp.text();
    const cartAlertText = await page.locator('#cart-alert').textContent();

    assert.equal(uploadRequests, 1, 'Exactly one upload request must be sent despite rapid duplicate click and concurrent availability drop');
    assert.equal(
      uploadStatus,
      202,
      `Real reference submission failed: status=${uploadStatus}, body=${uploadBodyText.slice(0, 300)}, cartAlert=${cartAlertText}, backendLogs=${backendLogs.slice(-1200)}`
    );

    await page.waitForSelector('#view-checkout.active-view', { timeout: 10000 });
    if (process.env.XEROXGO_CHECKOUT_SCREENSHOTS) await page.setViewportSize({ width: 420, height: 850 });
    await page.evaluate(() => {
      window.checkoutCopiedPINs = [];
      Object.defineProperty(navigator, 'clipboard', {
        value: { writeText: async (pin) => { window.checkoutCopiedPINs.push(pin); } },
      });
    });
    const expiry = page.locator('#pin-expiry-text');
    const copy = page.locator('#btn-copy-pin');
    const startNew = page.locator('#btn-start-new-order');
    const title = page.locator('#checkout-title');
    const unavailable = page.locator('#checkout-status-unavailable');
    const screenshot = async (name) => {
      const dir = process.env.XEROXGO_CHECKOUT_SCREENSHOTS;
      if (!dir) return;
      fs.mkdirSync(dir, { recursive: true });
      await page.screenshot({ path: path.join(dir, name + '.png'), fullPage: true, animations: 'disabled' });
    };
    await expiry.waitFor({ state: 'visible' });
    assert.match(await expiry.textContent(), /^PIN expires in \d{2}:\d{2}$/);
    const pinDigits = await page.locator('.pin-digit-box').allTextContents();
    assert.match(pinDigits.join(''), /^\d{4}$/, 'Checkout must display valid 4-digit PIN');
    assert.equal(await copy.isEnabled(), true);
    assert.equal(await startNew.isVisible(), false);
    await screenshot('valid-unpaid');
    await copy.click();
    assert.deepEqual(await page.evaluate(() => window.checkoutCopiedPINs), [pinDigits.join('')]);

    // The real backend provided the initial receipt and tracking state. Drive the
    // subsequent snapshots at the HTTP boundary without dispatching a print job.
    let snapshot;
    let trackingAvailable = false;
    await page.route('**/api/orders/*/status', async (route) => {
      if (!trackingAvailable) {
        await route.fulfill({ status: 503 });
        return;
      }
      const orderId = new URL(route.request().url()).pathname.split('/')[3];
      await route.fulfill({ json: { order_id: orderId, ...snapshot } });
    });
    await unavailable.waitFor({ state: 'visible' });
    assert.equal(await title.textContent(), 'Your order is ready!');
    assert.equal(await page.locator('#availability-barrier').isVisible(), false);

    snapshot = { status: 'PENDING_PAYMENT', pin_expires_at: new Date(Date.now() - 1000).toISOString(), pin_expired: false };
    trackingAvailable = true;
    await title.filter({ hasText: 'Your PIN has expired' }).waitFor();
    assert.equal(await unavailable.isVisible(), false);
    assert.equal(await expiry.isVisible(), false);
    assert.equal(await copy.isDisabled(), true);
    assert.equal(await page.locator('#checkout-icon-warning').isVisible(), true);
    await copy.dispatchEvent('click');
    assert.deepEqual(await page.evaluate(() => window.checkoutCopiedPINs), [pinDigits.join('')]);
    assert.equal(await page.locator('#pin-digit-boxes').isVisible(), false);
    assert.equal(await startNew.isVisible(), false, 'Local expiry alone must not make the order replaceable');
    const subtitle = page.locator('#checkout-subtitle');
    snapshot = { ...snapshot, pin_expired: true, can_start_new_order: false };
    await subtitle.filter({ hasText: 'Checkout is still in progress' }).waitFor();
    assert.equal(await startNew.isVisible(), false);
    assert.equal(await copy.isDisabled(), true);
    assert.equal(await expiry.isVisible(), false);
    await screenshot('expired-active-checkout');

    snapshot = { ...snapshot, can_start_new_order: true };
    await startNew.waitFor({ state: 'visible' });
    await screenshot('expired');
    trackingAvailable = false;
    await unavailable.waitFor({ state: 'visible' });
    assert.equal(await startNew.isVisible(), false, 'A tracking failure revokes the visible replacement action');

    snapshot = { ...snapshot, can_start_new_order: false };
    trackingAvailable = true;
    await subtitle.filter({ hasText: 'Checkout is still in progress' }).waitFor();
    snapshot = { status: 'PAID_WAITING', can_start_new_order: false, pin_expires_at: '2100-01-01T00:00:00Z', display_code: '2468' };
    await title.filter({ hasText: 'Payment received' }).waitFor();
    assert.equal(await expiry.isVisible(), false);
    assert.equal(await startNew.isVisible(), false);
    assert.equal(await copy.isVisible(), false);
    assert.equal(await copy.isDisabled(), true);
    assert.equal(await page.locator('#pin-digit-boxes').isVisible(), false);
    assert.doesNotMatch(await page.locator('#view-checkout').innerText(), /2468|Recovery PIN/);
    await copy.dispatchEvent('click');
    assert.deepEqual(await page.evaluate(() => window.checkoutCopiedPINs), [pinDigits.join('')]);
    assert.ok(await page.evaluate(() => Object.keys(sessionStorage).some(key => key.startsWith('xeroxgo_recovery_'))));
    await screenshot('paid-waiting');

    snapshot = { ...snapshot, status: 'PRINTING', total_pages: 1, pages_printed: 0, total_documents: 1, completed_documents: 0 };
    await title.filter({ hasText: 'Printing your documents' }).waitFor();
    assert.match(await page.locator('#checkout-status-msg').textContent(), /0 of 1 pages recorded.*0 of 1 documents complete/);
    assert.equal(await copy.isVisible(), false);
    assert.equal(await page.locator('#checkout-payment-notice').isVisible(), false);
    assert.equal(await page.locator('.checkout-ready-card #checkout-progress').isVisible(), true);
    assert.equal(await page.getByText('Kiosk Progress', { exact: true }).count(), 0);
    await screenshot('printing');

    snapshot = { ...snapshot, status: 'PAUSED_ERROR', error_reason: 'Paper jam' };
    await title.filter({ hasText: 'Printing paused' }).waitFor();
    assert.match(await page.locator('#checkout-subtitle').textContent(), /paper jam.*eligible for a refund/i);
    assert.equal(await page.locator('#checkout-icon-warning').isVisible(), true);
    assert.equal(await startNew.isVisible(), false);
    await screenshot('paused');

    snapshot = { ...snapshot, status: 'COMPLETED', pages_printed: 1, completed_documents: 1 };
    await title.filter({ hasText: 'Printing complete' }).waitFor();
    assert.equal(await copy.isVisible(), false);
    assert.equal(await expiry.isVisible(), false);
    await screenshot('completed');
    await startNew.click();
    await page.waitForSelector('#availability-barrier:not(.hidden)', { timeout: 10000 });
    await context.close();
  }

  assert.deepEqual(pageErrors, [], `Unexpected pageerror(s): ${JSON.stringify(pageErrors)}`);
});
