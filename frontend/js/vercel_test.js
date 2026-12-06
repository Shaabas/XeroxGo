const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { execFileSync } = require('node:child_process');

const FRONTEND_DIR = path.resolve(__dirname, '..');
const DUMMY_PROXY_SECRET = 'dummy-ci-proxy-secret-do-not-emit-987654';

function compileVercelConfig() {
  const binPath = path.join(FRONTEND_DIR, 'node_modules', '.bin', 'config');
  const stdout = execFileSync(binPath, ['compile'], {
    cwd: FRONTEND_DIR,
    env: {
      ...process.env,
      XEROXGO_PROXY_SECRET: DUMMY_PROXY_SECRET,
    },
    encoding: 'utf8',
  });
  return JSON.parse(stdout);
}

test('Vercel Config — vercel.json removed and vercel.ts compiles cleanly', () => {
  assert.equal(
    fs.existsSync(path.join(FRONTEND_DIR, 'vercel.json')),
    false,
    'frontend/vercel.json must be removed in favor of frontend/vercel.ts'
  );
  assert.equal(
    fs.existsSync(path.join(FRONTEND_DIR, 'vercel.ts')),
    true,
    'frontend/vercel.ts must exist'
  );

  const compiled = compileVercelConfig();
  assert.equal(compiled.git?.deploymentEnabled, false);
});

test('Vercel Config — .vercelignore excludes node_modules, test files, and package manifests', () => {
  const ignorePath = path.join(FRONTEND_DIR, '.vercelignore');
  assert.equal(fs.existsSync(ignorePath), true, 'frontend/.vercelignore must exist');
  const lines = fs
    .readFileSync(ignorePath, 'utf8')
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter(Boolean);
  for (const expected of ['node_modules', 'package.json', 'package-lock.json', 'js/*_test.js', '.vercel']) {
    assert.equal(lines.includes(expected), true, `.vercelignore must exclude ${expected}`);
  }
});

test('Vercel Config — rewrites preserve all routes and inject X-XeroxGo-Proxy-Secret via deploymentEnv', () => {
  const compiled = compileVercelConfig();
  assert.equal(compiled.rewrites.length, 9);

  // /api/:match* and /pay/:match* use request.headers set transform with $XEROXGO_PROXY_SECRET
  const apiRewrite = compiled.rewrites[0];
  assert.match('/api/orders/123', new RegExp(apiRewrite.src));
  assert.match('/api/staff/login', new RegExp(apiRewrite.src));
  assert.equal(apiRewrite.dest, 'https://xeroxgo-cloud.onrender.com/api/$1');
  assert.deepEqual(apiRewrite.transforms, [
    {
      type: 'request.headers',
      op: 'set',
      target: { key: 'x-xeroxgo-proxy-secret' },
      args: '$XEROXGO_PROXY_SECRET',
      env: ['XEROXGO_PROXY_SECRET'],
    },
  ]);

  const payRewrite = compiled.rewrites[1];
  assert.match('/pay/checkout', new RegExp(payRewrite.src));
  assert.equal(payRewrite.dest, 'https://xeroxgo-cloud.onrender.com/pay/$1');
  assert.deepEqual(payRewrite.transforms, [
    {
      type: 'request.headers',
      op: 'set',
      target: { key: 'x-xeroxgo-proxy-secret' },
      args: '$XEROXGO_PROXY_SECRET',
      env: ['XEROXGO_PROXY_SECRET'],
    },
  ]);

  const staticAndHealthRewrites = compiled.rewrites.slice(2);
  assert.deepEqual(staticAndHealthRewrites, [
    { source: '/admin', destination: '/admin.html' },
    { source: '/admin/:match*', destination: '/admin.html' },
    { source: '/attendant', destination: '/attendant.html' },
    { source: '/attendant/:match*', destination: '/attendant.html' },
    { source: '/k/:kiosk_id', destination: '/' },
    { source: '/k/:kiosk_id/', destination: '/' },
    { source: '/healthz', destination: 'https://xeroxgo-cloud.onrender.com/healthz' },
  ]);
});

test('Vercel Config — headers preserve all Cache-Control and security headers without leaking proxy secret', () => {
  const compiled = compileVercelConfig();
  assert.equal(compiled.headers.length, 12);

  const expectedNoCacheSources = [
    '/admin(.*)',
    '/js/admin.js(.*)',
    '/css/admin.css(.*)',
    '/attendant(.*)',
    '/js/attendant.js(.*)',
    '/css/attendant.css(.*)',
    '/js/portal.js(.*)',
    '/css/portal.css(.*)',
    '/k/(.*)',
    '/',
    '/index.html',
  ];

  for (let i = 0; i < expectedNoCacheSources.length; i++) {
    assert.deepEqual(compiled.headers[i], {
      source: expectedNoCacheSources[i],
      headers: [
        {
          key: 'Cache-Control',
          value: 'no-cache, no-store, must-revalidate',
        },
      ],
    });
  }

  const securityHeaders = compiled.headers[11];
  assert.equal(securityHeaders.source, '/(.*)');
  assert.deepEqual(securityHeaders.headers, [
    { key: 'X-Content-Type-Options', value: 'nosniff' },
    { key: 'X-Frame-Options', value: 'DENY' },
    { key: 'Referrer-Policy', value: 'strict-origin-when-cross-origin' },
    { key: 'Permissions-Policy', value: 'camera=(), microphone=(), geolocation=()' },
    {
      key: 'Content-Security-Policy',
      value:
        "default-src 'self'; script-src 'self' 'unsafe-inline'; worker-src 'self' blob:; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src 'self' https://fonts.gstatic.com; img-src 'self' data: blob: https:; connect-src 'self' https://xeroxgo-cloud.onrender.com wss://xeroxgo-cloud.onrender.com; frame-src 'none'; object-src 'none'; base-uri 'self';",
    },
  ]);

  // Ensure proxy secret is never in response headers
  for (const rule of compiled.headers) {
    for (const hdr of rule.headers) {
      assert.notEqual(hdr.key.toLowerCase(), 'x-xeroxgo-proxy-secret');
    }
  }
});

test('Vercel Config — no literal proxy secret in compiled config or public static assets', () => {
  const compiledRaw = JSON.stringify(compileVercelConfig());
  assert.equal(compiledRaw.includes(DUMMY_PROXY_SECRET), false);

  const vercelTs = fs.readFileSync(path.join(FRONTEND_DIR, 'vercel.ts'), 'utf8');
  assert.equal(vercelTs.includes(DUMMY_PROXY_SECRET), false);
  assert.equal(vercelTs.includes("deploymentEnv('XEROXGO_PROXY_SECRET')"), true);

  const assetDirs = [
    FRONTEND_DIR,
    path.join(FRONTEND_DIR, 'js'),
    path.join(FRONTEND_DIR, 'css'),
  ];
  for (const dir of assetDirs) {
    for (const entry of fs.readdirSync(dir)) {
      if (!entry.endsWith('.html') && !entry.endsWith('.js') && !entry.endsWith('.css')) {
        continue;
      }
      if (entry.endsWith('_test.js')) {
        continue;
      }
      const content = fs.readFileSync(path.join(dir, entry), 'utf8');
      assert.equal(
        content.includes('XEROXGO_PROXY_SECRET'),
        false,
        `Public asset ${entry} must not reference XEROXGO_PROXY_SECRET`
      );
      assert.equal(
        content.toLowerCase().includes('x-xeroxgo-proxy-secret'),
        false,
        `Public asset ${entry} must not embed X-XeroxGo-Proxy-Secret`
      );
    }
  }
});
