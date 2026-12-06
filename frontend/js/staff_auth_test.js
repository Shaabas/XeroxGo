const test = require('node:test');
const assert = require('node:assert/strict');
const api = require('./staff_api.js');
const session = require('./staff_session.js');

function jsonResponse(status, body) {
  return {
    ok: status >= 200 && status < 300,
    status,
    async text() {
      return JSON.stringify(body);
    }
  };
}

test('Staff Auth — flat login and /me response contract (no nested user fallback)', async () => {
  const flatLogin = await api.loginStaff(
    { username: 'att1', password: 'Password!1234' },
    async () => jsonResponse(200, { ok: true, username: 'att1', role: 'ATTENDANT', enabled: true })
  );
  assert.equal(flatLogin.username, 'att1');
  assert.equal(flatLogin.role, 'ATTENDANT');

  await assert.rejects(
    () => api.loginStaff(
      { username: 'att1', password: 'Password!1234' },
      async () => jsonResponse(200, { ok: true, user: { username: 'att1', role: 'ATTENDANT' } })
    ),
    /Invalid staff identity response/
  );

  const flatMe = await api.fetchStaffSession(
    async () => jsonResponse(200, { username: 'admin', role: 'ADMIN', enabled: true })
  );
  assert.equal(flatMe.username, 'admin');
  assert.equal(flatMe.role, 'ADMIN');
});

test('Staff Auth — role-aware routing and unsafe redirect rejection', () => {
  assert.equal(session.resolvePostLoginDestination('ADMIN', ''), '/admin');
  assert.equal(session.resolvePostLoginDestination('ATTENDANT', ''), '/attendant');
  assert.equal(session.resolvePostLoginDestination('ADMIN', '/attendant'), '/attendant');
  assert.equal(session.resolvePostLoginDestination('ATTENDANT', '/admin'), '/attendant');

  // External or protocol-relative redirects must be rejected.
  assert.equal(session.sanitizeNextRoute('https://evil.example/admin'), null);
  assert.equal(session.sanitizeNextRoute('//evil.example/admin'), null);
  assert.equal(session.sanitizeNextRoute('javascript:alert(1)'), null);
  assert.equal(session.resolvePostLoginDestination('ADMIN', 'https://evil.example'), '/admin');
});

test('Staff Auth — workspace access distinguishes 401 unauthenticated from 5xx/network errors', async () => {
  // Unauthenticated -> redirect to /login?next=...
  const unauth = await session.resolveWorkspaceAccess({
    targetRoute: '/admin',
    fetchImpl: async () => jsonResponse(401, { error: 'unauthorized' })
  });
  assert.equal(unauth.state, session.AUTH_STATE.UNAUTHENTICATED);
  assert.equal(unauth.redirectTo, '/login?next=%2Fadmin');

  // Service 503 -> SERVICE_UNAVAILABLE, no redirect to /login
  const dbDown = await session.resolveWorkspaceAccess({
    targetRoute: '/admin',
    fetchImpl: async () => jsonResponse(503, { error: 'authentication service unavailable' })
  });
  assert.equal(dbDown.state, session.AUTH_STATE.SERVICE_UNAVAILABLE);
  assert.equal(dbDown.redirectTo, null);

  // Network error -> SERVICE_UNAVAILABLE, no redirect to /login
  const netErr = await session.resolveWorkspaceAccess({
    targetRoute: '/attendant',
    fetchImpl: async () => {
      throw new Error('ECONNREFUSED');
    }
  });
  assert.equal(netErr.state, session.AUTH_STATE.SERVICE_UNAVAILABLE);
  assert.equal(netErr.redirectTo, null);
});

test('Staff Auth — attendant accessing /admin redirects to /attendant without logout', async () => {
  let calledUrl = null;
  const res = await session.resolveWorkspaceAccess({
    targetRoute: '/admin',
    fetchImpl: async (url) => {
      calledUrl = url;
      return jsonResponse(200, { username: 'att1', role: 'ATTENDANT', enabled: true });
    }
  });
  assert.equal(calledUrl, '/api/staff/me');
  assert.equal(res.state, session.AUTH_STATE.AUTHENTICATED);
  assert.equal(res.redirectTo, '/attendant');
});

test('Staff Auth — logout failure is surfaced and does not redirect', async () => {
  const okRes = await session.performLogout({
    fetchImpl: async () => jsonResponse(200, { ok: true })
  });
  assert.equal(okRes.ok, true);
  assert.equal(okRes.redirectTo, '/login');

  const failRes = await session.performLogout({
    fetchImpl: async () => jsonResponse(500, { error: 'failed to revoke session' })
  });
  assert.equal(failRes.ok, false);
  assert.equal(failRes.redirectTo, null);
  assert.match(failRes.error, /failed to revoke session/);
});

test('Staff Auth — password change requires reauthentication', async () => {
  const res = await session.performPasswordChange({
    currentPassword: 'OldPassword!123',
    newPassword: 'NewPassword!456',
    fetchImpl: async () => jsonResponse(200, { ok: true })
  });
  assert.equal(res.ok, true);
  assert.equal(res.redirectTo, '/login?reason=password_changed');
});

test('Staff Auth — duplicate login submission prevention', async () => {
  let releaseLogin;
  let calls = 0;
  const ctrl = session.createLoginController({
    fetchImpl: async () => {
      calls += 1;
      await new Promise((resolve) => {
        releaseLogin = resolve;
      });
      return jsonResponse(200, { ok: true, username: 'admin', role: 'ADMIN', enabled: true });
    }
  });

  const p1 = ctrl.submit({ username: 'admin', password: 'AdminStrongPassword!1' });
  assert.equal(ctrl.isSubmitting(), true);
  const p2 = await ctrl.submit({ username: 'admin', password: 'AdminStrongPassword!1' });
  assert.equal(p2.ignored, true);
  assert.equal(calls, 1);

  releaseLogin();
  const r1 = await p1;
  assert.equal(r1.ok, true);
  assert.equal(r1.redirectTo, '/admin');
  assert.equal(ctrl.isSubmitting(), false);
});

test('Staff Auth — bounded request rejects timeout and empty/malformed HTTP 200 responses', async () => {
  await assert.rejects(
    () => api.logoutStaff(
      () => new Promise((_, reject) => {
        setTimeout(() => {
          const err = new Error('aborted');
          err.name = 'AbortError';
          reject(err);
        }, 5);
      }),
      { timeoutMs: 20 }
    ),
    /timed out/i
  );

  await assert.rejects(
    () => api.logoutStaff(async () => ({ ok: true, status: 200, async text() { return ''; } })),
    /Invalid or empty response/
  );

  await assert.rejects(
    () => api.changeStaffPassword(
      { currentPassword: 'OldPassword!123', newPassword: 'NewPassword!456' },
      async () => jsonResponse(200, {})
    ),
    /confirmation missing/i
  );
});

test('Staff Auth — concurrent session expiry triggers only one redirect', () => {
  const handler = session.createSessionExpiryHandler();
  const redirects = [];
  let beforeCount = 0;

  const first = handler({
    targetRoute: '/attendant',
    onBeforeRedirect: () => { beforeCount += 1; },
    navigateFn: (url) => redirects.push(url),
  });
  const second = handler({
    targetRoute: '/attendant',
    onBeforeRedirect: () => { beforeCount += 1; },
    navigateFn: (url) => redirects.push(url),
  });

  assert.equal(first, true);
  assert.equal(second, false);
  assert.equal(beforeCount, 1);
  assert.deepEqual(redirects, ['/login?next=%2Fattendant']);
});

test('Staff Auth — real AbortController cancels stalled response body and preserves TIMEOUT classification', async () => {
  let observedSignal = null;
  await assert.rejects(
    () => api.fetchStaffSession(
      async (_url, opts) => {
        observedSignal = opts.signal;
        return {
          ok: true,
          status: 200,
          text() {
            return new Promise((_resolve, reject) => {
              opts.signal.addEventListener('abort', () => {
                const err = new Error('The operation was aborted');
                err.name = 'AbortError';
                reject(err);
              }, { once: true });
            });
          }
        };
      },
      { timeoutMs: 15 }
    ),
    (err) => err instanceof api.StaffAPIError && err.code === 'TIMEOUT'
  );
  assert.equal(observedSignal && observedSignal.aborted, true);
});

test('Staff Auth — 403/429 on /api/staff/me and malformed identity produce recoverable error without login redirect', async () => {
  for (const status of [403, 429]) {
    const res = await session.resolveWorkspaceAccess({
      targetRoute: '/admin',
      fetchImpl: async () => jsonResponse(status, { error: 'unexpected status' }),
    });
    assert.equal(res.state, session.AUTH_STATE.SERVICE_UNAVAILABLE);
    assert.equal(res.redirectTo, null);
  }

  for (const badBody of [
    { username: 123, role: 'ADMIN' },
    { username: '   ', role: 'ADMIN' },
    { username: 'user1', role: 'GUEST' },
  ]) {
    await assert.rejects(
      () => api.fetchStaffSession(async () => jsonResponse(200, badBody)),
      /Invalid staff identity response/
    );
  }
});
