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
  return {
    PATH: process.env.PATH || '/usr/local/bin:/usr/bin:/bin',
    HOME: tmpDir,
    TMPDIR: tmpDir,
    XEROXGO_CLOUD_DB: dbPath,
    XEROXGO_JOBS_DIR: jobsDir,
    XEROXGO_DEV_MODE: '1',
    XEROXGO_ADMIN_USER: 'admin',
    XEROXGO_ADMIN_PASSWORD: 'AdminStrongPassword!1',
  };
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
  if (filePath.endsWith('.js')) return 'application/javascript; charset=utf-8';
  if (filePath.endsWith('.css')) return 'text/css; charset=utf-8';
  if (filePath.endsWith('.png')) return 'image/png';
  if (filePath.endsWith('.svg')) return 'image/svg+xml';
  if (filePath.endsWith('.ico')) return 'image/x-icon';
  return 'application/octet-stream';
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
      if (rel === '/login') rel = '/login.html';
      else if (rel === '/admin') rel = '/admin.html';
      else if (rel === '/attendant') rel = '/attendant.html';
      else if (rel === '/') rel = '/index.html';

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

test('F1.1 Browser Harness — buildIsolatedBackendEnv strips external DB, storage, and XeroxGo env vars', () => {
  const prev = {
    DATABASE_URL: process.env.DATABASE_URL,
    XEROXGO_TEST_POSTGRES_URL: process.env.XEROXGO_TEST_POSTGRES_URL,
    SUPABASE_URL: process.env.SUPABASE_URL,
    SUPABASE_SERVICE_ROLE_KEY: process.env.SUPABASE_SERVICE_ROLE_KEY,
    XEROXGO_PROXY_SECRET: process.env.XEROXGO_PROXY_SECRET,
  };
  try {
    process.env.DATABASE_URL = 'postgres://prod-user:secret@prod.db.example:5432/prod';
    process.env.XEROXGO_TEST_POSTGRES_URL = 'postgres://test@pg.example/test';
    process.env.SUPABASE_URL = 'https://prod.supabase.co';
    process.env.SUPABASE_SERVICE_ROLE_KEY = 'service-role-secret';
    process.env.XEROXGO_PROXY_SECRET = 'prod-proxy-secret';

    const env = buildIsolatedBackendEnv({
      tmpDir: '/tmp/isolated-dir',
      dbPath: '/tmp/isolated-dir/test.db',
      jobsDir: '/tmp/isolated-dir/jobs',
    });

    assert.equal(env.DATABASE_URL, undefined);
    assert.equal(env.XEROXGO_TEST_POSTGRES_URL, undefined);
    assert.equal(env.SUPABASE_URL, undefined);
    assert.equal(env.SUPABASE_SERVICE_ROLE_KEY, undefined);
    assert.equal(env.XEROXGO_PROXY_SECRET, undefined);
    assert.equal(env.XEROXGO_CLOUD_DB, '/tmp/isolated-dir/test.db');
    assert.equal(env.XEROXGO_JOBS_DIR, '/tmp/isolated-dir/jobs');
    assert.equal(env.XEROXGO_DEV_MODE, '1');
  } finally {
    for (const [k, v] of Object.entries(prev)) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
  }
});

async function startIsolatedBrowserHarness() {
  const browserPath = findBrowserExecutable();
  assert.ok(browserPath, 'Expected Chromium/Chrome executable for Playwright browser integration');

  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'xeroxgo-f11-e2e-'));
  const binPath = path.join(tmpDir, 'cloud-server');
  const dbPath = path.join(tmpDir, 'test.db');
  const jobsDir = path.join(tmpDir, 'jobs');
  fs.mkdirSync(jobsDir, { recursive: true });

  execFileSync('go', ['build', '-o', binPath, './cloud-backend/cmd/server'], {
    cwd: REPO_ROOT,
    stdio: 'pipe',
  });

  const backendPort = await getFreePort();
  const { server: proxyServer, port: proxyPort } = await startStaticAndAPIProxy(backendPort);
  const baseUrl = `http://127.0.0.1:${proxyPort}`;

  const backendProc = spawn(binPath, [`--addr=127.0.0.1:${backendPort}`], {
    cwd: REPO_ROOT,
    env: buildIsolatedBackendEnv({ tmpDir, dbPath, jobsDir }),
    stdio: 'pipe',
  });

  await waitForHealthz(backendPort);
  const browser = await chromium.launch({
    executablePath: browserPath,
    headless: true,
    args: ['--no-sandbox', '--disable-dev-shm-usage'],
  });

  return {
    baseUrl,
    browser,
    async close() {
      if (browser) await browser.close().catch(() => {});
      proxyServer.close();
      await stopChildProcess(backendProc);
      fs.rmSync(tmpDir, { recursive: true, force: true });
    },
  };
}

test('F1.1 Browser Integration (Admin) — unauthenticated redirects, 5xx/network retry, failed logout, and mounted admin revocation', async () => {
  const harness = await startIsolatedBrowserHarness();
  const { baseUrl, browser } = harness;
  try {
    const context = await browser.newContext();
    const page = await context.newPage();
    const pageErrors = [];
    page.on('pageerror', (err) => pageErrors.push(err.message));

    // 1. Unauthenticated /admin and /attendant redirect to /login
    await page.goto(`${baseUrl}/admin`, { waitUntil: 'networkidle' });
    assert.match(page.url(), /\/login\?next=%2Fadmin$/);

    await page.goto(`${baseUrl}/attendant`, { waitUntil: 'networkidle' });
    assert.match(page.url(), /\/login\?next=%2Fattendant$/);

    // 2. Network and 5xx session-verification failures show retryable view and recover
    let intercept503 = true;
    await page.route('**/api/staff/me', async (route) => {
      if (intercept503) {
        intercept503 = false;
        await route.fulfill({
          status: 503,
          contentType: 'application/json',
          body: JSON.stringify({ error: 'authentication service unavailable' }),
        });
        return;
      }
      await route.continue();
    });
    await page.goto(`${baseUrl}/admin`, { waitUntil: 'networkidle' });
    await page.waitForSelector('#service-unavailable-view:not(.hidden)');
    assert.match(page.url(), /\/admin$/);
    await page.click('#service-retry-btn');
    await page.waitForURL(`${baseUrl}/login?next=%2Fadmin`);
    await page.unroute('**/api/staff/me');

    let interceptNet = true;
    await page.route('**/api/staff/me', async (route) => {
      if (interceptNet) {
        interceptNet = false;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });
    await page.goto(`${baseUrl}/attendant`, { waitUntil: 'networkidle' });
    await page.waitForSelector('#service-unavailable-view:not(.hidden)');
    assert.match(page.url(), /\/attendant$/);
    await page.click('#service-retry-btn');
    await page.waitForURL(`${baseUrl}/login?next=%2Fattendant`);
    await page.unroute('**/api/staff/me');

    // 3. Invalid credentials show error and remain on /login
    await page.fill('#login-username', 'admin');
    await page.fill('#login-password', 'WrongPassword!999');
    await page.click('#login-submit-btn');
    await page.waitForSelector('#login-error:not(.hidden)');
    assert.match(await page.textContent('#login-error'), /invalid/i);
    assert.match(page.url(), /\/login/);

    // 4. ADMIN login succeeds, lands on /admin, and restores on reload
    await page.goto(`${baseUrl}/login`, { waitUntil: 'networkidle' });
    await page.fill('#login-username', 'admin');
    await page.fill('#login-password', 'AdminStrongPassword!1');
    await page.click('#login-submit-btn');
    await page.waitForURL(`${baseUrl}/admin`);
    await page.waitForSelector('#logout-btn');

    await page.reload({ waitUntil: 'networkidle' });
    await page.waitForSelector('#logout-btn');
    assert.equal(page.url(), `${baseUrl}/admin`);

    // 5. Failed logout is reported and retains workspace; retry succeeds
    let failLogout = true;
    await page.route('**/api/staff/logout', async (route) => {
      if (failLogout) {
        failLogout = false;
        await route.fulfill({
          status: 500,
          contentType: 'application/json',
          body: JSON.stringify({ error: 'failed to revoke session' }),
        });
        return;
      }
      await route.continue();
    });
    await page.click('#logout-btn');
    await page.waitForSelector('#toast:not(.hidden)');
    assert.match(await page.textContent('#toast-message'), /failed to revoke session/i);
    assert.equal(page.url(), `${baseUrl}/admin`);
    await page.click('#logout-btn');
    await page.waitForURL(`${baseUrl}/login`);
    await page.unroute('**/api/staff/logout');

    // 6. Session revocation while ADMIN workspace is mounted triggers redirect to /login
    await page.fill('#login-username', 'admin');
    await page.fill('#login-password', 'AdminStrongPassword!1');
    await page.click('#login-submit-btn');
    await page.waitForURL(`${baseUrl}/admin`);
    await page.waitForSelector('#logout-btn');

    await page.evaluate(async () => {
      await fetch('/api/staff/logout', { method: 'POST', credentials: 'same-origin' });
    });
    await page.click('#tab-nav-ads');
    await page.waitForURL(`${baseUrl}/login?next=%2Fadmin`);
    assert.deepEqual(pageErrors, [], `Unexpected uncaught page errors: ${pageErrors.join('; ')}`);
  } finally {
    await harness.close();
  }
});

test('F1.1 Browser Integration (Attendant) — flat contract, workspace isolation, wrong password, revocation, and password change', async () => {
  const harness = await startIsolatedBrowserHarness();
  const { baseUrl, browser } = harness;
  try {
    const adminContext = await browser.newContext();
    const adminPage = await adminContext.newPage();
    const context = await browser.newContext();
    const page = await context.newPage();
    const pageErrors = [];
    adminPage.on('pageerror', (err) => pageErrors.push(err.message));
    page.on('pageerror', (err) => pageErrors.push(err.message));

    // 1. Admin logs in and creates attendant1
    await adminPage.goto(`${baseUrl}/login`, { waitUntil: 'networkidle' });
    await adminPage.fill('#login-username', 'admin');
    await adminPage.fill('#login-password', 'AdminStrongPassword!1');
    await adminPage.click('#login-submit-btn');
    await adminPage.waitForURL(`${baseUrl}/admin`);

    const createAttStatus = await adminPage.evaluate(async () => {
      const r = await fetch('/api/admin/staff', {
        method: 'POST',
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          username: 'attendant1',
          password: 'AttendantPass!123',
          role: 'ATTENDANT',
        }),
      });
      return r.status;
    });
    assert.equal(createAttStatus, 201);

    // 2. ATTENDANT login -> /attendant (flat contract) + refresh
    await page.goto(`${baseUrl}/login`, { waitUntil: 'networkidle' });
    await page.fill('#login-username', 'attendant1');
    await page.fill('#login-password', 'AttendantPass!123');
    await page.click('#login-submit-btn');
    await page.waitForURL(`${baseUrl}/attendant`);
    await page.waitForSelector('#portal-view:not(.hidden)');
    assert.equal(await page.textContent('#staff-username'), 'attendant1');
    assert.equal(await page.textContent('#staff-role-badge'), 'ATTENDANT');

    // 3. ATTENDANT visiting /admin redirects to /attendant WITHOUT revoking session
    await page.goto(`${baseUrl}/admin`, { waitUntil: 'networkidle' });
    await page.waitForURL(`${baseUrl}/attendant`);
    await page.waitForSelector('#portal-view:not(.hidden)');

    // 4. Incorrect current password on /attendant does NOT log out authenticated user
    await page.click('#open-password-btn');
    await page.fill('#cur-password', 'WrongCurrent!999');
    await page.fill('#new-password', 'AttendantNewPass!456');
    await page.click('#password-submit');
    await page.waitForSelector('#password-feedback:not(.hidden)');
    assert.match(await page.textContent('#password-feedback'), /invalid current password/i);
    assert.equal(page.url(), `${baseUrl}/attendant`);
    await page.click('#refresh-btn');
    await page.waitForSelector('#portal-view:not(.hidden)');

    // 5. Session revocation while ATTENDANT workspace is mounted (via admin reset-password)
    const resetStatus = await adminPage.evaluate(async () => {
      const r = await fetch('/api/admin/staff/attendant1/reset-password', {
        method: 'POST',
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ new_password: 'AttendantReset!789' }),
      });
      return r.status;
    });
    assert.equal(resetStatus, 200);
    await page.click('#refresh-btn');
    await page.waitForURL(`${baseUrl}/login?next=%2Fattendant`);

    // 6. Login with reset password, change password -> /login?reason=password_changed, verify clean storage
    await page.fill('#login-username', 'attendant1');
    await page.fill('#login-password', 'AttendantReset!789');
    await page.click('#login-submit-btn');
    await page.waitForURL(`${baseUrl}/attendant`);
    await page.waitForSelector('#portal-view:not(.hidden)');

    await page.click('#open-password-btn');
    await page.fill('#cur-password', 'AttendantReset!789');
    await page.fill('#new-password', 'AttendantFinal!999');
    await page.click('#password-submit');
    await page.waitForURL(`${baseUrl}/login?reason=password_changed`);

    const storageCounts = await page.evaluate(() => ({
      local: window.localStorage.length,
      session: window.sessionStorage.length,
    }));
    assert.deepEqual(storageCounts, { local: 0, session: 0 });
    assert.deepEqual(pageErrors, [], `Unexpected uncaught page errors: ${pageErrors.join('; ')}`);

    await adminContext.close();
  } finally {
    await harness.close();
  }
});
