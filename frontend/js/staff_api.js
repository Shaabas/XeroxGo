(function (root) {
  'use strict';

  const DEFAULT_AUTH_TIMEOUT_MS = 10000;

  class StaffAPIError extends Error {
    constructor(message, status, code, data) {
      super(message || 'Request failed');
      this.name = 'StaffAPIError';
      this.status = typeof status === 'number' ? status : 0;
      this.code = code || 'REQUEST_FAILED';
      this.data = data || null;
    }
  }

  async function parseResponseJSONStrict(res) {
    if (!res) {
      return { ok: false, data: null };
    }
    let text;
    try {
      text = await res.text();
    } catch (err) {
      if (err && err.name === 'AbortError') {
        throw err;
      }
      return { ok: false, data: null };
    }
    if (!text || !text.trim()) {
      return { ok: false, data: null };
    }
    try {
      const parsed = JSON.parse(text);
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
        return { ok: false, data: null };
      }
      return { ok: true, data: parsed };
    } catch (_) {
      return { ok: false, data: null };
    }
  }

  async function consumeBodyWithAbort(res, signal) {
    if (!signal) {
      return parseResponseJSONStrict(res);
    }
    if (signal.aborted) {
      const abortErr = new Error('The operation was aborted');
      abortErr.name = 'AbortError';
      throw abortErr;
    }

    let onAbort;
    const abortPromise = new Promise((_, reject) => {
      onAbort = () => {
        const abortErr = new Error('The operation was aborted');
        abortErr.name = 'AbortError';
        reject(abortErr);
      };
      signal.addEventListener('abort', onAbort, { once: true });
    });

    try {
      return await Promise.race([parseResponseJSONStrict(res), abortPromise]);
    } finally {
      if (onAbort) {
        signal.removeEventListener('abort', onAbort);
      }
    }
  }

  function classifyErrorCode(status) {
    if (status === 401) return 'UNAUTHENTICATED';
    if (status === 403) return 'FORBIDDEN';
    if (status === 429) return 'RATE_LIMITED';
    if (status >= 500) return 'SERVICE_UNAVAILABLE';
    if (status === 0) return 'NETWORK_ERROR';
    return 'REQUEST_FAILED';
  }

  async function staffRequest(url, options, fetchImpl) {
    const fetchFn = fetchImpl || (typeof fetch === 'function' ? fetch : null);
    if (!fetchFn) {
      throw new StaffAPIError('Fetch API unavailable.', 0, 'NETWORK_ERROR', null);
    }

    const opts = Object.assign({}, options || {});
    const timeoutMs = (typeof opts.timeoutMs === 'number' && opts.timeoutMs > 0)
      ? opts.timeoutMs
      : DEFAULT_AUTH_TIMEOUT_MS;
    delete opts.timeoutMs;

    opts.credentials = 'same-origin';
    opts.headers = Object.assign({ 'Content-Type': 'application/json' }, opts.headers || {});
    if (opts.body && typeof opts.body !== 'string') {
      opts.body = JSON.stringify(opts.body);
    }

    const ctrl = (typeof AbortController === 'function' && !opts.signal) ? new AbortController() : null;
    if (ctrl) {
      opts.signal = ctrl.signal;
    }
    let timedOut = false;
    const timer = ctrl ? setTimeout(() => {
      timedOut = true;
      ctrl.abort();
    }, timeoutMs) : null;

    try {
      const res = await fetchFn(url, opts);
      const parsed = await consumeBodyWithAbort(res, opts.signal || null);
      const data = parsed.data || {};
      if (!res.ok) {
        const fallbackMsg = res.status >= 500
          ? 'Authentication service unavailable. Please try again.'
          : (res.status === 401 ? 'Authentication required.' : `Request failed (HTTP ${res.status})`);
        throw new StaffAPIError(data.error || fallbackMsg, res.status, classifyErrorCode(res.status), data);
      }

      if (!parsed.ok) {
        throw new StaffAPIError(`Invalid or empty response from ${url}.`, 502, 'SERVICE_UNAVAILABLE', null);
      }
      return data;
    } catch (err) {
      if (err instanceof StaffAPIError) {
        throw err;
      }
      if (timedOut || (err && err.name === 'AbortError')) {
        throw new StaffAPIError('Authentication request timed out. Please try again.', 0, 'TIMEOUT', null);
      }
      const msg = (err && err.message) ? err.message : 'Unable to reach server.';
      throw new StaffAPIError('Service unreachable: ' + msg, 0, 'NETWORK_ERROR', null);
    } finally {
      if (timer !== null) {
        clearTimeout(timer);
      }
    }
  }

  function assertFlatStaffIdentity(data, endpoint) {
    const validUser = data && typeof data === 'object' &&
      typeof data.username === 'string' && data.username.trim() !== '';
    const validRole = validUser && (data.role === 'ADMIN' || data.role === 'ATTENDANT');
    if (!validUser || !validRole) {
      throw new StaffAPIError(`Invalid staff identity response from ${endpoint}.`, 502, 'SERVICE_UNAVAILABLE', data);
    }
    return data;
  }

  async function loginStaff(credentials, fetchImpl, options) {
    const creds = credentials || {};
    const data = await staffRequest('/api/staff/login', Object.assign({
      method: 'POST',
      body: {
        username: String(creds.username || '').trim(),
        password: String(creds.password || '')
      }
    }, options || {}), fetchImpl);
    if (data.ok !== true) {
      throw new StaffAPIError(data.error || 'Invalid credentials', 401, 'UNAUTHENTICATED', data);
    }
    return assertFlatStaffIdentity(data, '/api/staff/login');
  }

  async function fetchStaffSession(fetchImpl, options) {
    const data = await staffRequest('/api/staff/me', Object.assign({ method: 'GET' }, options || {}), fetchImpl);
    return assertFlatStaffIdentity(data, '/api/staff/me');
  }

  async function logoutStaff(fetchImpl, options) {
    const data = await staffRequest('/api/staff/logout', Object.assign({
      method: 'POST',
      body: {}
    }, options || {}), fetchImpl);
    if (!data || data.ok !== true) {
      throw new StaffAPIError((data && data.error) || 'Logout confirmation missing.', 502, 'SERVICE_UNAVAILABLE', data);
    }
    return data;
  }

  async function changeStaffPassword(payload, fetchImpl, options) {
    const body = payload || {};
    const data = await staffRequest('/api/staff/password', Object.assign({
      method: 'POST',
      body: {
        current_password: String(body.currentPassword || ''),
        new_password: String(body.newPassword || '')
      }
    }, options || {}), fetchImpl);
    if (!data || data.ok !== true) {
      throw new StaffAPIError((data && data.error) || 'Password change confirmation missing.', 502, 'SERVICE_UNAVAILABLE', data);
    }
    return data;
  }

  const exported = {
    DEFAULT_AUTH_TIMEOUT_MS,
    StaffAPIError,
    staffRequest,
    loginStaff,
    fetchStaffSession,
    logoutStaff,
    changeStaffPassword
  };

  if (typeof module !== 'undefined' && module.exports) {
    module.exports = exported;
  }
  if (root && typeof root === 'object') {
    root.XeroxGoStaffAPI = exported;
  }
})(typeof window !== 'undefined' ? window : globalThis);
