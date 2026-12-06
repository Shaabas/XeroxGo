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

test('F1.1 Browser Integration — real Go staff auth handlers and unified /login lifecycle', async (t) => {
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
    env: {
      ...process.env,
      XEROXGO_CLOUD_DB: dbPath,
      XEROXGO_JOBS_DIR: jobsDir,
      XEROXGO_DEV_MODE: '1',
      XEROXGO_ALLOWED_ORIGINS: baseUrl,
      XEROXGO_ADMIN_USER: 'admin',
      XEROXGO_ADMIN_PASSWORD: 'AdminStrongPassword!1',
    },
    stdio: 'pipe',
  });

  let browser;
  try {
    await waitForHealthz(backendPort);

    browser = await chromium.launch({
      executablePath: browserPath,
      headless: true,
      args: ['--no-sandbox', '--disable-dev-shm-usage'],
    });

    const context = await browser.newContext();
    const page = await context.newPage();

    // 1. Unauthenticated /admin and /attendant redirect to /login
    await page.goto(`${baseUrl}/admin`, { waitUntil: 'networkidle' });
    assert.match(page.url(), /\/login\?next=%2Fadmin$/);

    await page.goto(`${baseUrl}/attendant`, { waitUntil: 'networkidle' });
    assert.match(page.url(), /\/login\?next=%2Fattendant$/);

    // 2. Invalid credentials show error and remain on /login
    await page.fill('#login-username', 'admin');
    await page.fill('#login-password', 'WrongPassword!999');
    await page.click('#login-submit-btn');
    await page.waitForSelector('#login-error:not(.hidden)');
    const errText = await page.textContent('#login-error');
    assert.match(errText, /invalid/i);
    assert.match(page.url(), /\/login/);

    // 3. ADMIN login succeeds, lands on /admin, restores on reload, and creates an attendant user
    await page.goto(`${baseUrl}/login`, { waitUntil: 'networkidle' });
    await page.fill('#login-username', 'admin');
    await page.fill('#login-password', 'AdminStrongPassword!1');
    await page.click('#login-submit-btn');
    await page.waitForURL(`${baseUrl}/admin`);
    await page.waitForSelector('#logout-btn');

    await page.reload({ waitUntil: 'networkidle' });
    await page.waitForSelector('#logout-btn');
    assert.equal(page.url(), `${baseUrl}/admin`);

    // Create attendant account via real admin endpoint from browser context
    const createAttStatus = await page.evaluate(async () => {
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

    // 4. ADMIN can access /attendant and /login redirects back to /admin
    await page.goto(`${baseUrl}/attendant`, { waitUntil: 'networkidle' });
    await page.waitForSelector('#portal-view:not(.hidden)');
    assert.equal(await page.textContent('#staff-username'), 'admin');
    assert.equal(await page.textContent('#staff-role-badge'), 'ADMIN');

    await page.goto(`${baseUrl}/login`, { waitUntil: 'networkidle' });
    await page.waitForURL(`${baseUrl}/admin`);

    // 5. ADMIN logout -> /login
    await page.click('#logout-btn');
    await page.waitForURL(`${baseUrl}/login`);

    // 6. ATTENDANT login -> /attendant (verifies flat login & /me contract)
    await page.fill('#login-username', 'attendant1');
    await page.fill('#login-password', 'AttendantPass!123');
    await page.click('#login-submit-btn');
    await page.waitForURL(`${baseUrl}/attendant`);
    await page.waitForSelector('#portal-view:not(.hidden)');
    assert.equal(await page.textContent('#staff-username'), 'attendant1');
    assert.equal(await page.textContent('#staff-role-badge'), 'ATTENDANT');

    // 7. ATTENDANT visiting /admin redirects to /attendant WITHOUT revoking session
    await page.goto(`${baseUrl}/admin`, { waitUntil: 'networkidle' });
    await page.waitForURL(`${baseUrl}/attendant`);
    await page.waitForSelector('#portal-view:not(.hidden)');
    await page.reload({ waitUntil: 'networkidle' });
    await page.waitForSelector('#portal-view:not(.hidden)');

    // 8. Password change on /attendant revokes session and forces reauthentication
    await page.click('#open-password-btn');
    await page.fill('#cur-password', 'AttendantPass!123');
    await page.fill('#new-password', 'AttendantNewPass!456');
    await page.click('#password-submit');
    await page.waitForURL(`${baseUrl}/login?reason=password_changed`);

    // Old password rejected, new password succeeds
    await page.fill('#login-username', 'attendant1');
    await page.fill('#login-password', 'AttendantPass!123');
    await page.click('#login-submit-btn');
    await page.waitForSelector('#login-error:not(.hidden)');

    await page.fill('#login-password', 'AttendantNewPass!456');
    await page.click('#login-submit-btn');
    await page.waitForURL(`${baseUrl}/attendant`);
    await page.waitForSelector('#portal-view:not(.hidden)');

    // 9. Verify no staff credentials or session tokens in localStorage or sessionStorage
    const storageCounts = await page.evaluate(() => ({
      local: window.localStorage.length,
      session: window.sessionStorage.length,
    }));
    assert.deepEqual(storageCounts, { local: 0, session: 0 });

    // 10. Attendant logout -> /login
    await page.click('#logout-btn');
    await page.waitForURL(`${baseUrl}/login`);
  } finally {
    if (browser) await browser.close().catch(() => {});
    proxyServer.close();
    backendProc.kill('SIGTERM');
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});
