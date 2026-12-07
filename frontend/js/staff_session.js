(function (root) {
  'use strict';

  const api = (typeof module !== 'undefined' && module.exports)
    ? require('./staff_api.js')
    : root.XeroxGoStaffAPI;

  const AUTH_STATE = {
    CHECKING: 'checking',
    AUTHENTICATED: 'authenticated',
    UNAUTHENTICATED: 'unauthenticated',
    SERVICE_UNAVAILABLE: 'service_unavailable'
  };

  function getDefaultRouteForRole(role) {
    if (role === 'ADMIN') return '/admin';
    if (role === 'ATTENDANT') return '/attendant';
    return null;
  }

  function sanitizeNextRoute(rawNext) {
    if (typeof rawNext !== 'string') return null;
    const trimmed = rawNext.trim();
    if (trimmed === '/admin' || trimmed === '/attendant') {
      return trimmed;
    }
    return null;
  }

  function canRoleAccessRoute(role, route) {
    if (role === 'ADMIN') {
      return route === '/admin' || route === '/attendant';
    }
    if (role === 'ATTENDANT') {
      return route === '/attendant';
    }
    return false;
  }

  function resolvePostLoginDestination(role, rawNext) {
    const safeNext = sanitizeNextRoute(rawNext);
    if (safeNext && canRoleAccessRoute(role, safeNext)) {
      return safeNext;
    }
    return getDefaultRouteForRole(role);
  }

  function isServiceError(err) {
    if (!err) return false;
    return err.code === 'NETWORK_ERROR' ||
      err.code === 'TIMEOUT' ||
      err.code === 'SERVICE_UNAVAILABLE' ||
      err.status === 0 ||
      err.status >= 500;
  }

  function createSessionExpiryHandler() {
    let redirecting = false;
    return function handleWorkspaceSessionExpired(options) {
      if (redirecting) return false;
      redirecting = true;
      const opts = options || {};
      const targetRoute = sanitizeNextRoute(opts.targetRoute);
      const loginUrl = targetRoute ? `/login?next=${encodeURIComponent(targetRoute)}` : '/login';
      if (typeof opts.onBeforeRedirect === 'function') {
        try { opts.onBeforeRedirect(); } catch (_) {}
      }
      if (typeof opts.navigateFn === 'function') {
        opts.navigateFn(loginUrl);
      } else if (typeof window !== 'undefined' && window.location) {
        window.location.replace(loginUrl);
      }
      return true;
    };
  }

  const handleWorkspaceSessionExpired = createSessionExpiryHandler();

  function isUnauthenticatedError(err) {
    return Boolean(err && (err.status === 401 || err.code === 'UNAUTHENTICATED'));
  }

  async function resolveWorkspaceAccess(options) {
    const opts = options || {};
    const targetRoute = opts.targetRoute === '/admin' ? '/admin' : '/attendant';
    const fetchSessionFn = opts.fetchSessionImpl || ((f) => api.fetchStaffSession(f));

    try {
      const user = await fetchSessionFn(opts.fetchImpl);
      if (canRoleAccessRoute(user.role, targetRoute)) {
        return {
          state: AUTH_STATE.AUTHENTICATED,
          user,
          redirectTo: null,
          error: null
        };
      }
      const permittedRoute = getDefaultRouteForRole(user.role);
      return {
        state: permittedRoute ? AUTH_STATE.AUTHENTICATED : AUTH_STATE.SERVICE_UNAVAILABLE,
        user: permittedRoute ? user : null,
        redirectTo: permittedRoute || null,
        error: permittedRoute ? null : 'Unsupported staff role.'
      };
    } catch (err) {
      if (isUnauthenticatedError(err)) {
        return {
          state: AUTH_STATE.UNAUTHENTICATED,
          user: null,
          redirectTo: `/login?next=${encodeURIComponent(targetRoute)}`,
          error: null
        };
      }
      return {
        state: AUTH_STATE.SERVICE_UNAVAILABLE,
        user: null,
        redirectTo: null,
        error: (err && err.message) ? err.message : 'Authentication service is temporarily unavailable.'
      };
    }
  }

  async function resolveLoginPageAccess(options) {
    const opts = options || {};
    const fetchSessionFn = opts.fetchSessionImpl || ((f) => api.fetchStaffSession(f));

    try {
      const user = await fetchSessionFn(opts.fetchImpl);
      const dest = resolvePostLoginDestination(user.role, opts.rawNext);
      if (dest) {
        return {
          state: AUTH_STATE.AUTHENTICATED,
          user,
          redirectTo: dest,
          error: null
        };
      }
      return {
        state: AUTH_STATE.SERVICE_UNAVAILABLE,
        user: null,
        redirectTo: null,
        error: 'Account role is not authorized for staff portals.'
      };
    } catch (err) {
      if (isUnauthenticatedError(err)) {
        return {
          state: AUTH_STATE.UNAUTHENTICATED,
          user: null,
          redirectTo: null,
          error: null
        };
      }
      return {
        state: AUTH_STATE.SERVICE_UNAVAILABLE,
        user: null,
        redirectTo: null,
        error: (err && err.message) ? err.message : 'Unable to verify existing session. You may still sign in.'
      };
    }
  }

  async function performLogout(options) {
    const opts = options || {};
    const logoutFn = opts.logoutImpl || ((f) => api.logoutStaff(f));
    try {
      await logoutFn(opts.fetchImpl);
      return { ok: true, redirectTo: '/login', error: null };
    } catch (err) {
      if (err && (err.status === 401 || err.code === 'UNAUTHENTICATED')) {
        return { ok: true, redirectTo: '/login', error: null };
      }
      return {
        ok: false,
        redirectTo: null,
        error: (err && err.message) ? err.message : 'Failed to sign out. Please try again.'
      };
    }
  }

  async function performPasswordChange(options) {
    const opts = options || {};
    const changeFn = opts.changePasswordImpl || ((p, f) => api.changeStaffPassword(p, f));
    await changeFn({
      currentPassword: opts.currentPassword,
      newPassword: opts.newPassword
    }, opts.fetchImpl);
    return {
      ok: true,
      redirectTo: '/login?reason=password_changed'
    };
  }

  function createLoginController(options) {
    const opts = options || {};
    const loginFn = opts.loginImpl || ((c, f) => api.loginStaff(c, f));
    let inFlight = false;

    return {
      isSubmitting: () => inFlight,
      async submit({ username, password, rawNext }) {
        if (inFlight) {
          return { ignored: true };
        }
        const trimmedUser = String(username || '').trim();
        const rawPass = String(password || '');
        if (!trimmedUser || !rawPass) {
          return {
            ok: false,
            error: 'Username and password are required.',
            redirectTo: null
          };
        }

        inFlight = true;
        try {
          const user = await loginFn({ username: trimmedUser, password: rawPass }, opts.fetchImpl);
          const redirectTo = resolvePostLoginDestination(user.role, rawNext);
          if (!redirectTo) {
            return {
              ok: false,
              error: 'Account role is not authorized for staff portals.',
              redirectTo: null
            };
          }
          return {
            ok: true,
            user,
            redirectTo,
            error: null
          };
        } catch (err) {
          return {
            ok: false,
            error: (err && err.message) ? err.message : 'Sign in failed.',
            redirectTo: null,
            code: err && err.code
          };
        } finally {
          inFlight = false;
        }
      }
    };
  }

  const exported = {
    AUTH_STATE,
    getDefaultRouteForRole,
    sanitizeNextRoute,
    canRoleAccessRoute,
    resolvePostLoginDestination,
    isServiceError,
    createSessionExpiryHandler,
    handleWorkspaceSessionExpired,
    resolveWorkspaceAccess,
    resolveLoginPageAccess,
    performLogout,
    performPasswordChange,
    createLoginController
  };

  if (typeof module !== 'undefined' && module.exports) {
    module.exports = exported;
  }
  if (root && typeof root === 'object') {
    root.XeroxGoStaffSession = exported;
  }
})(typeof window !== 'undefined' ? window : globalThis);
