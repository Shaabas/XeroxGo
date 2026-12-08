const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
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

test('Vercel Config — vercel.json removed and vercel.ts compiles cleanly in routes format', () => {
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
  assert.equal(Array.isArray(compiled.routes), true);
  assert.equal(compiled.rewrites, undefined);
  assert.equal(compiled.headers, undefined);
});

test('Vercel Config — .vercelignore excludes runtime/test artifacts without hiding build manifests', () => {
  const ignorePath = path.join(FRONTEND_DIR, '.vercelignore');
  assert.equal(fs.existsSync(ignorePath), true, 'frontend/.vercelignore must exist');
  const lines = fs
    .readFileSync(ignorePath, 'utf8')
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter(Boolean);
  for (const expected of ['node_modules', 'js/*_test.js', '.vercel']) {
    assert.equal(lines.includes(expected), true, `.vercelignore must exclude ${expected}`);
  }
  for (const manifest of ['package.json', 'package-lock.json']) {
    assert.equal(
      lines.includes(manifest),
      false,
      `.vercelignore must NOT exclude ${manifest} so remote builder can install dependencies`
    );
  }
});

test('Vercel Config — routes preserve all rewrites, proxy secret transforms, and headers', () => {
  const compiled = compileVercelConfig();
  const routesList = compiled.routes;

  const securityRoute = routesList[0];
  assert.equal(securityRoute.src, '/(.*)');
  assert.equal(securityRoute.continue, true);
  assert.deepEqual(securityRoute.headers, {
    'X-Content-Type-Options': 'nosniff',
    'X-Frame-Options': 'DENY',
    'Referrer-Policy': 'strict-origin-when-cross-origin',
    'Permissions-Policy': 'camera=(), microphone=(), geolocation=()',
    'Content-Security-Policy':
      "default-src 'self'; script-src 'self' 'unsafe-inline'; worker-src 'self' blob:; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src 'self' https://fonts.gstatic.com; img-src 'self' data: blob: https:; connect-src 'self' https://xeroxgo-cloud.onrender.com wss://xeroxgo-cloud.onrender.com https://ftqtagndujzquonpjmfx.storage.supabase.co/storage/v1/upload/resumable/; frame-src 'none'; object-src 'none'; base-uri 'self';",
  });

  const expectedNoCacheSrcs = [
    '/login(.*)',
    '/js/login.js(.*)',
    '/js/staff_api.js(.*)',
    '/js/staff_session.js(.*)',
    '/css/staff_auth.css(.*)',
    '/admin(.*)',
    '/js/admin.js(.*)',
    '/css/admin.css(.*)',
    '/attendant(.*)',
    '/js/attendant.js(.*)',
    '/css/attendant.css(.*)',
    '/js/portal.js(.*)',
    '/css/portal.css(.*)',
    '/k/(.*)',
    '^/$',
    '^/index\\.html$',
  ];
  for (let i = 0; i < expectedNoCacheSrcs.length; i++) {
    assert.deepEqual(routesList[1 + i], {
      src: expectedNoCacheSrcs[i],
      headers: { 'Cache-Control': 'no-cache, no-store, must-revalidate' },
      continue: true,
    });
  }

  const apiRewrite = routesList[17];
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

  const payRewrite = routesList[18];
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

  assert.deepEqual(routesList.slice(19), [
    { src: '^/healthz$', dest: 'https://xeroxgo-cloud.onrender.com/healthz' },
    { src: '^/(?:package(?:-lock)?\\.json|vercel\\.ts)$', status: 404 },
    { handle: 'filesystem' },
    { src: '^/login(?:/.*)?$', dest: '/login.html' },
    { src: '^/admin(?:/.*)?$', dest: '/admin.html' },
    { src: '^/attendant(?:/.*)?$', dest: '/attendant.html' },
    { src: '^/k/[^/]+/?$', dest: '/index.html' },
  ]);

  // Ensure proxy secret is never in response headers
  for (const rule of routesList) {
    if (rule.headers) {
      for (const key of Object.keys(rule.headers)) {
        assert.notEqual(key.toLowerCase(), 'x-xeroxgo-proxy-secret');
      }
    }
  }
});

test('Vercel Config — real vercel build succeeds locally and excludes build-only files from static output', () => {
  const tmpRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'xeroxgo-vercel-build-'));
  const workDir = path.join(tmpRoot, 'frontend');
  const outDir = path.join(tmpRoot, 'out');
  try {
    fs.cpSync(FRONTEND_DIR, workDir, {
      recursive: true,
      filter: (src) => path.basename(src) !== 'node_modules' && path.basename(src) !== '.vercel',
    });
    fs.symlinkSync(
      path.join(FRONTEND_DIR, 'node_modules'),
      path.join(workDir, 'node_modules'),
      'dir'
    );
    fs.mkdirSync(path.join(workDir, '.vercel'));
    fs.writeFileSync(
      path.join(workDir, '.vercel', 'project.json'),
      JSON.stringify({ projectId: 'prj_dummy', orgId: 'team_dummy', settings: { framework: null } })
    );

    const vercelBin = path.join(FRONTEND_DIR, 'node_modules', '.bin', 'vercel');
    execFileSync(vercelBin, ['build', '--prod', '--yes', '-o', outDir], {
      cwd: workDir,
      env: {
        ...process.env,
        XEROXGO_PROXY_SECRET: DUMMY_PROXY_SECRET,
      },
      stdio: 'pipe',
    });

    const builtConfig = JSON.parse(fs.readFileSync(path.join(outDir, 'config.json'), 'utf8'));
    assert.equal(builtConfig.version, 3);
    assert.equal(
      builtConfig.routes.some(
        (r) =>
          r.dest === 'https://xeroxgo-cloud.onrender.com/api/$1' &&
          r.transforms?.[0]?.op === 'set' &&
          r.transforms?.[0]?.target?.key === 'x-xeroxgo-proxy-secret'
      ),
      true
    );

    const staticEntries = fs.readdirSync(path.join(outDir, 'static'));
    for (const forbidden of ['package.json', 'package-lock.json', 'vercel.ts', 'node_modules']) {
      assert.equal(staticEntries.includes(forbidden), false, `static output must not contain ${forbidden}`);
    }
    const staticJsEntries = fs.readdirSync(path.join(outDir, 'static', 'js'));
    assert.equal(staticJsEntries.some((f) => f.endsWith('_test.js')), false, 'static/js must not contain test files');
  } finally {
    fs.rmSync(tmpRoot, { recursive: true, force: true });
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
