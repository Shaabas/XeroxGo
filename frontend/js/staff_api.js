(function (root) {
  'use strict';

  class StaffAPIError extends Error {
    constructor(message, status, code, data) {
      super(message || 'Request failed');
      this.name = 'StaffAPIError';
      this.status = typeof status === 'number' ? status : 0;
      this.code = code || 'REQUEST_FAILED';
      this.data = data || null;
    }
  }

  async function parseResponseJSON(res) {
    if (!res) return {};
    try {
      const text = await res.text();
      return text ? JSON.parse(text) : {};
    } catch (_) {
      return {};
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
    opts.credentials = 'same-origin';
    opts.headers = Object.assign({ 'Content-Type': 'application/json' }, opts.headers || {});
    if (opts.body && typeof opts.body !== 'string') {
      opts.body = JSON.stringify(opts.body);
    }

    let res;
    try {
      res = await fetchFn(url, opts);
    } catch (err) {
      const msg = (err && err.message) ? err.message : 'Unable to reach server.';
      throw new StaffAPIError('Service unreachable: ' + msg, 0, 'NETWORK_ERROR', null);
    }

    const data = await parseResponseJSON(res);
    if (!res.ok) {
      const fallbackMsg = res.status >= 500
        ? 'Authentication service unavailable. Please try again.'
        : (res.status === 401 ? 'Authentication required.' : `Request failed (HTTP ${res.status})`);
      throw new StaffAPIError(data.error || fallbackMsg, res.status, classifyErrorCode(res.status), data);
    }
    return data;
  }

  function assertFlatStaffIdentity(data, endpoint) {
    if (!data || typeof data !== 'object' || !data.username || !data.role) {
      throw new StaffAPIError(`Invalid staff identity response from ${endpoint}.`, 502, 'SERVICE_UNAVAILABLE', data);
    }
    return data;
  }

  async function loginStaff(credentials, fetchImpl) {
    const creds = credentials || {};
    const data = await staffRequest('/api/staff/login', {
      method: 'POST',
      body: {
        username: String(creds.username || '').trim(),
        password: String(creds.password || '')
      }
    }, fetchImpl);
    if (data.ok === false) {
      throw new StaffAPIError(data.error || 'Invalid credentials', 401, 'UNAUTHENTICATED', data);
    }
    return assertFlatStaffIdentity(data, '/api/staff/login');
  }

  async function fetchStaffSession(fetchImpl) {
    const data = await staffRequest('/api/staff/me', { method: 'GET' }, fetchImpl);
    return assertFlatStaffIdentity(data, '/api/staff/me');
  }

  async function logoutStaff(fetchImpl) {
    const data = await staffRequest('/api/staff/logout', {
      method: 'POST',
      body: {}
    }, fetchImpl);
    if (data && data.ok === false) {
      throw new StaffAPIError(data.error || 'Logout failed.', 500, 'SERVICE_UNAVAILABLE', data);
    }
    return data;
  }

  async function changeStaffPassword(payload, fetchImpl) {
    const body = payload || {};
    const data = await staffRequest('/api/staff/password', {
      method: 'POST',
      body: {
        current_password: String(body.currentPassword || ''),
        new_password: String(body.newPassword || '')
      }
    }, fetchImpl);
    if (data && data.ok === false) {
      throw new StaffAPIError(data.error || 'Failed to update password.', 400, 'REQUEST_FAILED', data);
    }
    return data;
  }

  const exported = {
    StaffAPIError,
    parseResponseJSON,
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
