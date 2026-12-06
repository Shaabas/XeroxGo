(function () {
  'use strict';

  if (typeof document === 'undefined') return;

  const session = window.XeroxGoStaffSession;
  const loader = document.getElementById('app-loader');
  const authPage = document.getElementById('auth-page');
  const form = document.getElementById('login-form');
  const userInput = document.getElementById('login-username');
  const pwdInput = document.getElementById('login-password');
  const errBox = document.getElementById('login-error');
  const infoBox = document.getElementById('login-info');
  const submitBtn = document.getElementById('login-submit-btn');

  function removeLoader() {
    if (loader) loader.remove();
  }

  function showInfo(msg) {
    if (!infoBox) return;
    if (!msg) {
      infoBox.classList.add('hidden');
      infoBox.textContent = '';
      return;
    }
    infoBox.textContent = msg;
    infoBox.classList.remove('hidden');
  }

  function showError(msg) {
    if (!errBox) return;
    if (!msg) {
      errBox.classList.add('hidden');
      errBox.textContent = '';
      return;
    }
    errBox.textContent = msg;
    errBox.classList.remove('hidden');
  }

  const params = new URLSearchParams(window.location.search);
  const rawNext = params.get('next') || '';
  const reason = params.get('reason') || '';

  const loginCtrl = session.createLoginController();

  if (form) {
    form.addEventListener('submit', async (e) => {
      e.preventDefault();
      if (loginCtrl.isSubmitting()) return;

      showError('');
      submitBtn.disabled = true;
      submitBtn.textContent = 'Signing in...';

      const result = await loginCtrl.submit({
        username: userInput ? userInput.value : '',
        password: pwdInput ? pwdInput.value : '',
        rawNext
      });

      if (result.ignored) return;

      if (result.ok && result.redirectTo) {
        if (pwdInput) pwdInput.value = '';
        window.location.replace(result.redirectTo);
        return;
      }

      showError(result.error || 'Sign in failed.');
      submitBtn.disabled = false;
      submitBtn.textContent = 'Sign In';
      if (pwdInput) pwdInput.focus();
    });
  }

  (async function init() {
    if (reason === 'password_changed') {
      showInfo('Password updated. Please sign in again.');
    }

    const res = await session.resolveLoginPageAccess({ rawNext });
    if (res.state === session.AUTH_STATE.AUTHENTICATED && res.redirectTo) {
      window.location.replace(res.redirectTo);
      return;
    }

    removeLoader();
    if (authPage) authPage.classList.remove('hidden');
    if (res.error) {
      showError(res.error);
    }
  })();
})();
