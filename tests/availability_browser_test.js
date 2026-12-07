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

function createMinimalValidPDFBuffer() {
  const objects = [
    '1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n',
    '2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n',
    '3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents 4 0 R >>\nendobj\n',
    '4 0 obj\n<< /Length 0 >>\nstream\n\nendstream\nendobj\n',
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
      fs.createReadStream(target).pipe(res);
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

test('Customer Availability Lifecycle Browser Integration (Real Go Backend + Isolated SQLite)', { timeout: 90000 }, async (t) => {
  const execPath = findBrowserExecutable();
  assert.ok(execPath, 'Chromium/Chrome executable must be available for browser integration tests');

  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'xeroxgo-avail-browser-'));
  const dbPath = path.join(tmpDir, 'cloud.db');
  const jobsDir = path.join(tmpDir, 'jobs');
  const serverBinPath = path.join(tmpDir, 'xeroxgo-cloud-server');
  const samplePdfPath = path.join(tmpDir, 'sample.pdf');
  fs.mkdirSync(jobsDir, { recursive: true });
  fs.writeFileSync(samplePdfPath, createMinimalValidPDFBuffer());

  execFileSync('go', ['build', '-o', serverBinPath, './cloud-backend/cmd/server'], {
    cwd: REPO_ROOT,
    stdio: 'pipe',
  });

  const backendPort = await getFreePort();
  const env = {
    ...buildIsolatedBackendEnv({ tmpDir, dbPath, jobsDir }),
    PORT: String(backendPort),
  };

  const backendProc = spawn(serverBinPath, [], {
    cwd: REPO_ROOT,
    env,
    stdio: ['ignore', 'pipe', 'pipe'],
  });

  let backendLogs = '';
  backendProc.stdout.on('data', (d) => { backendLogs += d.toString(); });
  backendProc.stderr.on('data', (d) => { backendLogs += d.toString(); });

  const proxy = await startStaticAndAPIProxy(backendPort);
  let browser = null;

  t.after(async () => {
    if (browser) await browser.close().catch(() => {});
    await new Promise((res) => proxy.server.close(() => res()));
    await stopChildProcess(backendProc);
    fs.rmSync(tmpDir, { recursive: true, force: true });
  });

  try {
    await waitForHealthz(backendPort, 30000);
  } catch (err) {
    throw new Error(`${err.message}\nBackend logs:\n${backendLogs}`);
  }

  // Verify real Go backend structured availability endpoint directly
  const directAvailResp = await fetch(`http://127.0.0.1:${backendPort}/api/k/kiosk-demo/availability`);
  assert.equal(directAvailResp.status, 200);
  assert.equal(directAvailResp.headers.get('cache-control'), 'no-store');
  const directAvailBody = await directAvailResp.json();
  assert.deepEqual(directAvailBody, { available: true, code: 'READY' });

  browser = await chromium.launch({
    executablePath: execPath,
    headless: true,
    args: ['--no-sandbox', '--disable-dev-shm-usage'],
  });
  const baseUrl = `http://127.0.0.1:${proxy.port}`;

  // 1. Canonical kiosk selection: /, /k/kiosk-demo, /k/kiosk-emu
  for (const [route, expectedKiosk] of [
    ['/', 'kiosk-demo'],
    ['/k/kiosk-demo', 'kiosk-demo'],
    ['/k/kiosk-emu', 'kiosk-emu'],
  ]) {
    const context = await browser.newContext();
    const page = await context.newPage();
    page.on('pageerror', (err) => console.error('[pageerror]', err));
    page.on('console', (msg) => {
      if (msg.type() === 'error') console.error('[console.error]', msg.text());
    });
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

  // 2. Empty session + unavailable -> barrier shown with retry; recovery hides barrier
  {
    const context = await browser.newContext();
    const page = await context.newPage();
    let mode = 'paper_unknown';
    await page.route('**/api/k/kiosk-demo/availability', async (route) => {
      if (mode === 'paper_unknown') {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          headers: { 'Cache-Control': 'no-store' },
          body: JSON.stringify({ available: false, code: 'PAPER_UNKNOWN' }),
        });
      } else {
        await route.continue();
      }
    });

    await page.goto(`${baseUrl}/k/kiosk-demo`, { waitUntil: 'domcontentloaded' });
    await page.waitForSelector('#availability-retry-btn:not(.hidden)', { timeout: 10000 });
    const barrierHidden = await page.locator('#availability-barrier').evaluate((el) => el.classList.contains('hidden'));
    assert.equal(barrierHidden, false, 'Empty session with PAPER_UNKNOWN must show barrier');

    mode = 'ready';
    await page.click('#availability-retry-btn');
    await page.waitForSelector('#availability-barrier.hidden', { state: 'attached', timeout: 10000 });
    await context.close();
  }

  // 3. Active draft workflow: never blocked by global barrier; Place Order disabled; removing final doc restores barrier; recovery enables Place Order & submits real order
  {
    const context = await browser.newContext();
    const page = await context.newPage();
    let mode = 'ready';
    await page.route('**/api/k/kiosk-demo/availability', async (route) => {
      if (mode === 'service_unavailable') {
        await route.fulfill({
          status: 503,
          contentType: 'application/json',
          headers: { 'Cache-Control': 'no-store' },
          body: JSON.stringify({ available: false, code: 'SERVICE_UNAVAILABLE' }),
        });
      } else {
        await route.continue();
      }
    });

    await page.goto(`${baseUrl}/k/kiosk-demo`, { waitUntil: 'domcontentloaded' });
    await page.waitForSelector('#availability-barrier.hidden', { state: 'attached', timeout: 10000 });

    // Upload a real PDF while ready
    await page.setInputFiles('#file-input', samplePdfPath);
    await page.waitForSelector('.doc-card', { timeout: 10000 });
    await page.waitForFunction(() => {
      const btn = document.getElementById('btn-review-order');
      return btn && !btn.disabled;
    }, { timeout: 10000 });

    // Kiosk becomes unavailable (503 SERVICE_UNAVAILABLE) mid-draft
    mode = 'service_unavailable';
    await page.evaluate(() => {
      document.dispatchEvent(new Event('visibilitychange'));
    });
    await page.waitForSelector('#availability-status-banner:not(.hidden)', { timeout: 10000 });

    const barrierHiddenWithDraft = await page.locator('#availability-barrier').evaluate((el) => el.classList.contains('hidden'));
    assert.equal(barrierHiddenWithDraft, true, 'Active draft must NEVER show full-screen blocking barrier');

    const placeOrderDisabled = await page.locator('#btn-review-order').isDisabled();
    assert.equal(placeOrderDisabled, true, 'Place Order must be disabled when availability is unverified/unavailable');

    const docCount = await page.locator('.doc-card').count();
    assert.equal(docCount, 1, 'Customer draft document must be preserved');

    // Recover to ready -> banner hides, Place Order re-enables, and real order submission succeeds
    mode = 'ready';
    await page.evaluate(() => {
      document.dispatchEvent(new Event('visibilitychange'));
    });
    await page.waitForSelector('#availability-status-banner.hidden', { state: 'attached', timeout: 10000 });
    await page.waitForFunction(() => {
      const btn = document.getElementById('btn-review-order');
      return btn && !btn.disabled;
    }, { timeout: 10000 });

    await page.click('#btn-review-order');
    await page.waitForSelector('#view-checkout.active-view', { timeout: 15000 });

    // Even if availability drops during checkout/PIN view, checkout remains visible and functional
    mode = 'service_unavailable';
    await page.evaluate(() => {
      document.dispatchEvent(new Event('visibilitychange'));
    });
    await new Promise((r) => setTimeout(r, 200));
    const checkoutActive = await page.locator('#view-checkout').evaluate((el) => el.classList.contains('active-view'));
    const barrierHiddenDuringCheckout = await page.locator('#availability-barrier').evaluate((el) => el.classList.contains('hidden'));
    assert.equal(checkoutActive, true, 'Checkout view must remain active when activeOrderId exists');
    assert.equal(barrierHiddenDuringCheckout, true, 'Barrier must remain hidden when activeOrderId exists');

    // Clicking "Start New Order" clears activeOrderId and cart -> empty session + unavailable immediately shows barrier
    await page.click('#btn-start-new-order');
    await page.waitForSelector('#availability-barrier:not(.hidden)', { timeout: 10000 });
    await context.close();
  }
});
