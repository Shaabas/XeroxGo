// XeroxGo Admin Dashboard Controller
(function () {
  'use strict';

  function createAdEditorState() {
    let modalSessionToken = 0;
    let editingId = '';
    let editingSortOrder = 0;
    let inFlightUploads = 0;

    return {
      openCreate() {
        modalSessionToken += 1;
        editingId = '';
        editingSortOrder = 0;
        inFlightUploads = 0;
        return modalSessionToken;
      },
      openEdit(ad) {
        modalSessionToken += 1;
        editingId = (ad && ad.id) ? String(ad.id) : '';
        editingSortOrder = (ad && typeof ad.sort_order === 'number' && Number.isFinite(ad.sort_order)) ? ad.sort_order : 0;
        inFlightUploads = 0;
        return modalSessionToken;
      },
      close() {
        modalSessionToken += 1;
        inFlightUploads = 0;
        return modalSessionToken;
      },
      beginUpload() {
        inFlightUploads += 1;
        return { token: modalSessionToken, finalized: false };
      },
      isCurrentSession(token) {
        return token === modalSessionToken;
      },
      finishUpload(uploadRec) {
        if (!uploadRec || typeof uploadRec !== 'object') {
          return { stale: true, alreadyFinalized: true, inFlight: inFlightUploads };
        }
        const stale = uploadRec.token !== modalSessionToken;
        if (uploadRec.finalized) {
          return { stale, alreadyFinalized: true, inFlight: inFlightUploads };
        }
        uploadRec.finalized = true;
        if (!stale) {
          inFlightUploads = Math.max(0, inFlightUploads - 1);
        }
        return { stale, alreadyFinalized: false, inFlight: inFlightUploads };
      },
      canSave() {
        return inFlightUploads === 0;
      },
      getSortOrder() {
        return editingSortOrder;
      },
      buildSavePayload(fields) {
        const payload = {
          title: String((fields && fields.title) || '').trim(),
          mobile_image_url: String((fields && fields.mobile_image_url) || '').trim(),
          kiosk_image_url: String((fields && fields.kiosk_image_url) || '').trim(),
          link_url: String((fields && fields.link_url) || '').trim(),
          sort_order: editingSortOrder,
          is_active: Boolean(fields && fields.is_active)
        };
        if (editingId) {
          payload.id = editingId;
        }
        return payload;
      }
    };
  }

  async function executeAdArtworkUpload({ editorState, uploadFn, parseJSON, onSuccess, onError, onStateChange }) {
    const parse = parseJSON || (async (res) => {
      const text = await res.text();
      if (!text) return {};
      return JSON.parse(text);
    });
    const uploadRec = editorState.beginUpload();
    if (onStateChange) onStateChange();
    try {
      const res = await uploadFn();
      const data = await parse(res);
      const done = editorState.finishUpload(uploadRec);
      if (done.stale) {
        return { stale: true };
      }
      if (!res.ok) {
        throw new Error((data && data.error) || 'Upload failed');
      }
      if (onSuccess) onSuccess(data);
      return { stale: false, ok: true, data };
    } catch (err) {
      const done = editorState.finishUpload(uploadRec);
      if (!done.stale && onError) {
        onError(err);
      }
      return { stale: done.stale, ok: false, error: err };
    } finally {
      editorState.finishUpload(uploadRec);
      if (onStateChange) onStateChange();
    }
  }

  // --- Estimator Math & Parsing Helpers ---
  function parsePositiveInteger(val) {
    if (val === null || val === undefined) return null;
    if (typeof val === 'number') {
      return (Number.isSafeInteger(val) && val > 0) ? val : null;
    }
    const str = String(val).trim();
    if (!/^\d+$/.test(str)) return null;
    const n = parseInt(str, 10);
    if (!Number.isSafeInteger(n) || n <= 0) return null;
    const normalizedStr = str.replace(/^0+/, '') || '0';
    if (String(n) !== normalizedStr) return null;
    return n;
  }

  function parseRupeesToPaise(valStr) {
    if (valStr === null || valStr === undefined) return null;
    const trimmed = String(valStr).trim();
    if (!/^\d+(\.\d{1,2})?$/.test(trimmed)) {
      return null;
    }
    const parts = trimmed.split('.');
    const r = parseInt(parts[0], 10);
    if (!Number.isSafeInteger(r) || r < 0) return null;
    const p = parts.length > 1 ? parseInt(parts[1].padEnd(2, '0'), 10) : 0;
    if (!Number.isSafeInteger(p) || p < 0 || p > 99) return null;

    const totalPaise = (r * 100) + p;
    if (!Number.isSafeInteger(totalPaise) || totalPaise <= 0) {
      return null;
    }
    return totalPaise;
  }

  function calculateEstimate(opts) {
    const failClosed = {
      valid: false,
      printedSidesPerCopy: null,
      totalSheets: null,
      totalCostPaise: null,
      printedSidesDisplay: '--',
      sheetsDisplay: '--',
      totalCostDisplay: '--'
    };

    if (!opts) {
      return failClosed;
    }

    const pages = parsePositiveInteger(opts.pages);
    const copies = parsePositiveInteger(opts.copies);
    const nUp = (opts.nUp === 2 || opts.nUp === '2') ? 2 : 1;
    const isDuplex = (opts.sides === 'double' || opts.sides === 'duplex');
    const isColor = (opts.mode === 'color');

    if (pages === null || copies === null) {
      return failClosed;
    }

    // Intermediate 1: Imposed printed sides per copy
    const imposedSidesPerCopy = Math.ceil(pages / nUp);
    if (!Number.isSafeInteger(imposedSidesPerCopy) || imposedSidesPerCopy <= 0) {
      return failClosed;
    }

    // Intermediate 2: Sheets per copy
    const sheetsPerCopy = isDuplex ? Math.ceil(imposedSidesPerCopy / 2) : imposedSidesPerCopy;
    if (!Number.isSafeInteger(sheetsPerCopy) || sheetsPerCopy <= 0) {
      return failClosed;
    }

    // Intermediate 3: Sheets × copies
    const totalSheets = sheetsPerCopy * copies;
    if (!Number.isSafeInteger(totalSheets) || totalSheets <= 0) {
      return failClosed;
    }

    // Physical calculations are valid: prepare response with valid sheet counts
    const rates = opts.rates || {};
    const simplexRate = isColor ? rates.colorSimplex : rates.bwSimplex;
    const duplexRate = isColor ? rates.colorDuplex : rates.bwDuplex;

    let totalCostPaise = null;
    let totalCostDisplay = '--';

    const isSafePositivePaise = (r) => (typeof r === 'number' && Number.isSafeInteger(r) && r > 0);
    const validSimplex = isSafePositivePaise(simplexRate);
    const validDuplex = isSafePositivePaise(duplexRate);

    if (!isDuplex) {
      if (validSimplex) {
        // Intermediate 4: Cost per copy for simplex
        const costPerCopyPaise = imposedSidesPerCopy * simplexRate;
        if (Number.isSafeInteger(costPerCopyPaise) && costPerCopyPaise > 0) {
          // Final: Total cost × copies
          const total = costPerCopyPaise * copies;
          if (Number.isSafeInteger(total) && total > 0) {
            totalCostPaise = total;
            totalCostDisplay = '₹' + (totalCostPaise / 100).toFixed(2);
          }
        }
      }
    } else {
      if (validSimplex && validDuplex) {
        // Intermediate 4: Full duplex sheets × duplex rate
        const fullSheets = Math.floor(imposedSidesPerCopy / 2);
        const fullSheetsCost = fullSheets * duplexRate;
        // Intermediate 5: Odd simplex side × simplex rate
        const oddSides = imposedSidesPerCopy % 2;
        const oddSidesCost = oddSides * simplexRate;

        if (Number.isSafeInteger(fullSheetsCost) && fullSheetsCost >= 0 &&
            Number.isSafeInteger(oddSidesCost) && oddSidesCost >= 0) {
          // Intermediate 6: Cost per copy
          const costPerCopyPaise = fullSheetsCost + oddSidesCost;
          if (Number.isSafeInteger(costPerCopyPaise) && costPerCopyPaise > 0) {
            // Final: Total cost × copies
            const total = costPerCopyPaise * copies;
            if (Number.isSafeInteger(total) && total > 0) {
              totalCostPaise = total;
              totalCostDisplay = '₹' + (totalCostPaise / 100).toFixed(2);
            }
          }
        }
      }
    }

    return {
      valid: true,
      printedSidesPerCopy: imposedSidesPerCopy,
      totalSheets: totalSheets,
      totalCostPaise: totalCostPaise,
      printedSidesDisplay: String(imposedSidesPerCopy),
      sheetsDisplay: String(totalSheets),
      totalCostDisplay: totalCostDisplay
    };
  }

  // --- API Request Helper ---
  function createOrdersRequestFence() {
    let revision = 0;
    return {
      invalidate() { revision++; },
      async load(read, render, renderError) {
        const request = ++revision;
        try {
          const data = await read();
          if (request === revision) render(data);
        } catch (error) {
          if (request === revision) renderError(error);
        }
      }
    };
  }

  async function apiRequest(endpoint, options = {}) {
    const headers = {
      ...(options.headers || {})
    };

    if (!(options.body instanceof FormData) && !headers['Content-Type']) {
      headers['Content-Type'] = 'application/json';
    }

    const config = {
      credentials: 'same-origin',
      ...options,
      headers
    };

    if (config.body && typeof config.body === 'object' && !(config.body instanceof FormData)) {
      config.body = JSON.stringify(config.body);
    }

    const res = await fetch(endpoint, config);
    if (res.status === 401 && typeof window !== 'undefined' && window.XeroxGoStaffSession) {
      if (endpoint !== '/api/staff/login' && endpoint !== '/api/staff/password') {
        window.XeroxGoStaffSession.handleWorkspaceSessionExpired({
          targetRoute: '/admin',
          navigateFn: (url) => window.location.replace(url)
        });
      }
    }
    return res;
  }

  // Helper to safely parse JSON responses
  async function parseResponseJSON(response) {
    if (!response) return {};
    if (typeof response.json === 'function' && typeof response.text !== 'function') {
      try {
        return await response.json();
      } catch (_) {
        return {};
      }
    }
    const text = await response.text();
    if (!text || text.trim() === '') {
      return {};
    }
    try {
      return JSON.parse(text);
    } catch (_) {
      return { error: text.trim() };
    }
  }

  // --- Pricing Controller & Estimator Initialization ---
  function initPricingController(context = {}) {
    const doc = context.document || (typeof document !== 'undefined' ? document : null);
    const api = context.apiRequest || (typeof apiRequest !== 'undefined' ? apiRequest : fetch);
    const toast = context.showToast || (typeof showToast !== 'undefined' ? showToast : () => {});
    const alertFn = context.alert || (typeof alert !== 'undefined' ? alert : () => {});

    if (!doc) return null;

    const pricingForm = doc.getElementById('pricing-form');
    const priceBwSimplexInput = doc.getElementById('price-bw-simplex-input');
    const priceBwDuplexInput = doc.getElementById('price-bw-duplex-input');
    const priceColorSimplexInput = doc.getElementById('price-color-simplex-input');
    const priceColorDuplexInput = doc.getElementById('price-color-duplex-input');
    const pricingColorEnabledToggle = doc.getElementById('pricing-color-enabled-toggle');
    const pricingSaveBtn = doc.getElementById('pricing-save-btn');

    const calcPagesInput = doc.getElementById('calc-pages-input');
    const calcCopiesInput = doc.getElementById('calc-copies-input');
    const calcNupSelect = doc.getElementById('calc-nup-select');
    const calcSidesSelect = doc.getElementById('calc-sides-select');
    const calcModeSelect = doc.getElementById('calc-mode-select');

    const calcResultSides = doc.getElementById('calc-result-sides');
    const calcResultSheets = doc.getElementById('calc-result-sheets');
    const calcResultTotal = doc.getElementById('calc-result-total');

    let currentBWSimplexPaise = null;
    let currentBWDuplexPaise = null;
    let currentColorSimplexPaise = null;
    let currentColorDuplexPaise = null;
    let currentColorEnabled = false;

    function getEffectiveRatePaise(inputEl, fallbackPaise) {
      if (inputEl) {
        const str = inputEl.value !== undefined && inputEl.value !== null ? String(inputEl.value).trim() : '';
        if (str === '') {
          return null;
        }
        return parseRupeesToPaise(str);
      }
      return fallbackPaise;
    }

    function syncColorInputsState() {
      const isColorEnabled = pricingColorEnabledToggle ? Boolean(pricingColorEnabledToggle.checked) : false;
      if (priceColorSimplexInput) {
        priceColorSimplexInput.disabled = !isColorEnabled;
      }
      if (priceColorDuplexInput) {
        priceColorDuplexInput.disabled = !isColorEnabled;
      }
    }

    function updateCostEstimator() {
      if (!calcPagesInput) return;

      const bwSimplexPaise = getEffectiveRatePaise(priceBwSimplexInput, currentBWSimplexPaise);
      const bwDuplexPaise = getEffectiveRatePaise(priceBwDuplexInput, currentBWDuplexPaise);
      const colorSimplexPaise = getEffectiveRatePaise(priceColorSimplexInput, currentColorSimplexPaise);
      const colorDuplexPaise = getEffectiveRatePaise(priceColorDuplexInput, currentColorDuplexPaise);

      const res = calculateEstimate({
        pages: calcPagesInput.value,
        copies: calcCopiesInput ? calcCopiesInput.value : 1,
        nUp: calcNupSelect ? calcNupSelect.value : 1,
        sides: calcSidesSelect ? calcSidesSelect.value : 'single',
        mode: calcModeSelect ? calcModeSelect.value : 'bw',
        rates: {
          bwSimplex: bwSimplexPaise,
          bwDuplex: bwDuplexPaise,
          colorSimplex: colorSimplexPaise,
          colorDuplex: colorDuplexPaise
        }
      });

      if (calcResultSides) calcResultSides.textContent = res.printedSidesDisplay;
      if (calcResultSheets) calcResultSheets.textContent = res.sheetsDisplay;
      if (calcResultTotal) calcResultTotal.textContent = res.totalCostDisplay;
    }

    async function loadPricing() {
      try {
        const res = await api('/api/admin/pricing');
        if (!res.ok) throw new Error('Failed to load pricing');
        const data = await parseResponseJSON(res);

        if (
          !data ||
          typeof data.bw_simplex_price_paise !== 'number' || !Number.isSafeInteger(data.bw_simplex_price_paise) || data.bw_simplex_price_paise <= 0 ||
          typeof data.bw_duplex_price_paise !== 'number' || !Number.isSafeInteger(data.bw_duplex_price_paise) || data.bw_duplex_price_paise <= 0 ||
          typeof data.color_simplex_price_paise !== 'number' || !Number.isSafeInteger(data.color_simplex_price_paise) || data.color_simplex_price_paise <= 0 ||
          typeof data.color_duplex_price_paise !== 'number' || !Number.isSafeInteger(data.color_duplex_price_paise) || data.color_duplex_price_paise <= 0
        ) {
          throw new Error('Invalid or incomplete pricing configuration received from server');
        }

        currentBWSimplexPaise = data.bw_simplex_price_paise;
        currentBWDuplexPaise = data.bw_duplex_price_paise;
        currentColorSimplexPaise = data.color_simplex_price_paise;
        currentColorDuplexPaise = data.color_duplex_price_paise;
        currentColorEnabled = Boolean(data.color_enabled);

        if (priceBwSimplexInput) {
          priceBwSimplexInput.value = (currentBWSimplexPaise / 100).toFixed(2);
          priceBwSimplexInput.disabled = false;
        }
        if (priceBwDuplexInput) {
          priceBwDuplexInput.value = (currentBWDuplexPaise / 100).toFixed(2);
          priceBwDuplexInput.disabled = false;
        }
        if (priceColorSimplexInput) {
          priceColorSimplexInput.value = (currentColorSimplexPaise / 100).toFixed(2);
        }
        if (priceColorDuplexInput) {
          priceColorDuplexInput.value = (currentColorDuplexPaise / 100).toFixed(2);
        }
        if (pricingColorEnabledToggle) {
          pricingColorEnabledToggle.checked = currentColorEnabled;
          pricingColorEnabledToggle.disabled = false;
        }
        syncColorInputsState();
        if (pricingSaveBtn) {
          pricingSaveBtn.disabled = false;
          pricingSaveBtn.textContent = 'Save Rates';
        }

        updateCostEstimator();
      } catch (err) {
        currentBWSimplexPaise = null;
        currentBWDuplexPaise = null;
        currentColorSimplexPaise = null;
        currentColorDuplexPaise = null;
        currentColorEnabled = false;

        if (priceBwSimplexInput) {
          priceBwSimplexInput.value = '';
          priceBwSimplexInput.placeholder = '--';
          priceBwSimplexInput.disabled = true;
        }
        if (priceBwDuplexInput) {
          priceBwDuplexInput.value = '';
          priceBwDuplexInput.placeholder = '--';
          priceBwDuplexInput.disabled = true;
        }
        if (priceColorSimplexInput) {
          priceColorSimplexInput.value = '';
          priceColorSimplexInput.placeholder = '--';
          priceColorSimplexInput.disabled = true;
        }
        if (priceColorDuplexInput) {
          priceColorDuplexInput.value = '';
          priceColorDuplexInput.placeholder = '--';
          priceColorDuplexInput.disabled = true;
        }
        if (pricingColorEnabledToggle) {
          pricingColorEnabledToggle.disabled = true;
        }
        if (pricingSaveBtn) {
          pricingSaveBtn.disabled = true;
          pricingSaveBtn.textContent = 'Pricing Unavailable';
        }

        updateCostEstimator();
        toast('Pricing load error: ' + err.message);
      }
    }

    // Register UI event handlers
    ['input', 'change'].forEach(evt => {
      if (calcPagesInput) calcPagesInput.addEventListener(evt, updateCostEstimator);
      if (calcCopiesInput) calcCopiesInput.addEventListener(evt, updateCostEstimator);
      if (priceBwSimplexInput) priceBwSimplexInput.addEventListener(evt, updateCostEstimator);
      if (priceBwDuplexInput) priceBwDuplexInput.addEventListener(evt, updateCostEstimator);
      if (priceColorSimplexInput) priceColorSimplexInput.addEventListener(evt, updateCostEstimator);
      if (priceColorDuplexInput) priceColorDuplexInput.addEventListener(evt, updateCostEstimator);
    });
    if (calcNupSelect) calcNupSelect.addEventListener('change', updateCostEstimator);
    if (calcSidesSelect) calcSidesSelect.addEventListener('change', updateCostEstimator);
    if (calcModeSelect) calcModeSelect.addEventListener('change', updateCostEstimator);
    if (pricingColorEnabledToggle) {
      pricingColorEnabledToggle.addEventListener('change', () => {
        syncColorInputsState();
        updateCostEstimator();
      });
    }

    if (pricingForm) {
      pricingForm.addEventListener('submit', async (e) => {
        e.preventDefault();
        if (pricingSaveBtn && pricingSaveBtn.disabled) {
          return;
        }
        const bwSimplexPaise = parseRupeesToPaise(priceBwSimplexInput ? priceBwSimplexInput.value : '');
        const bwDuplexPaise = parseRupeesToPaise(priceBwDuplexInput ? priceBwDuplexInput.value : '');
        const colorSimplexPaise = parseRupeesToPaise(priceColorSimplexInput ? priceColorSimplexInput.value : '');
        const colorDuplexPaise = parseRupeesToPaise(priceColorDuplexInput ? priceColorDuplexInput.value : '');
        const colorEnabled = pricingColorEnabledToggle ? Boolean(pricingColorEnabledToggle.checked) : false;

        if (bwSimplexPaise === null || bwDuplexPaise === null || colorSimplexPaise === null || colorDuplexPaise === null) {
          alertFn('All prices must be valid positive numbers with at most two decimal places.');
          return;
        }

        pricingSaveBtn.disabled = true;
        pricingSaveBtn.textContent = 'Saving...';

        try {
          const res = await api('/api/admin/pricing', {
            method: 'PUT',
            body: {
              bw_simplex_price_paise: bwSimplexPaise,
              bw_duplex_price_paise: bwDuplexPaise,
              color_simplex_price_paise: colorSimplexPaise,
              color_duplex_price_paise: colorDuplexPaise,
              color_enabled: colorEnabled
            }
          });

          if (!res.ok) {
            const data = await parseResponseJSON(res);
            throw new Error(data.error || 'Failed to save');
          }

          currentBWSimplexPaise = bwSimplexPaise;
          currentBWDuplexPaise = bwDuplexPaise;
          currentColorSimplexPaise = colorSimplexPaise;
          currentColorDuplexPaise = colorDuplexPaise;
          currentColorEnabled = colorEnabled;

          syncColorInputsState();
          updateCostEstimator();
          toast('Print rates saved');
        } catch (err) {
          alertFn('Save error: ' + err.message);
        } finally {
          if (pricingSaveBtn) {
            pricingSaveBtn.disabled = false;
            pricingSaveBtn.textContent = 'Save Rates';
          }
        }
      });
    }

    // Perform initial calculation on mount
    updateCostEstimator();

    return {
      loadPricing,
      updateCostEstimator,
      syncColorInputsState,
      getCurrentRates: () => ({
        bwSimplex: currentBWSimplexPaise,
        bwDuplex: currentBWDuplexPaise,
        colorSimplex: currentColorSimplexPaise,
        colorDuplex: currentColorDuplexPaise,
        colorEnabled: currentColorEnabled
      })
    };
  }

  function removeAppLoader() {
    const loader = document.getElementById('app-loader');
    if (loader) loader.remove();
  }

  function showServiceUnavailable(message) {
    removeAppLoader();
    const view = document.getElementById('service-unavailable-view');
    const msgEl = document.getElementById('service-unavailable-msg');
    const retryBtn = document.getElementById('service-retry-btn');
    if (msgEl && message) {
      msgEl.textContent = message;
    }
    if (retryBtn) {
      retryBtn.disabled = false;
      retryBtn.textContent = 'Retry';
    }
    if (view) view.classList.remove('hidden');
    if (retryBtn && !retryBtn._hasListener) {
      retryBtn._hasListener = true;
      retryBtn.addEventListener('click', () => {
        if (retryBtn.disabled) return;
        retryBtn.disabled = true;
        retryBtn.textContent = 'Retrying...';
        if (view) view.classList.add('hidden');
        checkSession();
      });
    }
  }

  // --- Session Validation (Standard Initialization Gate: No FOUC / Login Flash) ---
  async function checkSession() {
    const session = window.XeroxGoStaffSession;
    const res = await session.resolveWorkspaceAccess({ targetRoute: '/admin' });
    if (res.state === session.AUTH_STATE.AUTHENTICATED) {
      if (res.redirectTo) {
        window.location.replace(res.redirectTo);
        return;
      }
      removeAppLoader();
      mountDashboard(res.user);
      return;
    }
    if (res.state === session.AUTH_STATE.SERVICE_UNAVAILABLE) {
      showServiceUnavailable(res.error);
      return;
    }
    window.location.replace(res.redirectTo || '/login?next=%2Fadmin');
  }

  // --- Mount Dashboard ---
  function mountDashboard(userData) {

    const template = document.getElementById('dashboard-template');
    if (!template) return;

    const clone = template.content.cloneNode(true);
    document.body.appendChild(clone);

    initDashboard(userData);
  }

  // --- Dashboard Controller ---
  function initDashboard(userData) {
    // --- Global State ---
    let activeNavTab = 'overview';
    let ads = [];
    let currentPreviewIdx = 0;
    let previewTimer = null;
    let activePreviewTab = 'mobile';
    let isEditingInModal = false;
    const adEditorState = createAdEditorState();
    const modalSaveBtn = document.getElementById('modal-save-btn');

    function syncSaveButtonUploadLock() {
      if (modalSaveBtn) {
        modalSaveBtn.disabled = !adEditorState.canSave();
      }
    }

    let ordersFilter = {
      page: 0,
      limit: 25,
      total: 0,
      status: '',
      search: ''
    };

    // DOM Elements - Navigation & User
    const logoutBtn = document.getElementById('logout-btn');

    const tabNavOverview = document.getElementById('tab-nav-overview');
    const tabNavOrders = document.getElementById('tab-nav-orders');
    const tabNavPricing = document.getElementById('tab-nav-pricing');
    const tabNavAds = document.getElementById('tab-nav-ads');
    const tabNavStaff = document.getElementById('tab-nav-staff');

    const viewOverview = document.getElementById('view-overview');
    const viewOrders = document.getElementById('view-orders');
    const viewPricing = document.getElementById('view-pricing');
    const viewAds = document.getElementById('view-ads');
    const viewStaff = document.getElementById('view-staff');

    // Toast element
    const toastEl = document.getElementById('toast');
    const toastMessageEl = document.getElementById('toast-message');

    function showToast(message) {
      if (!toastEl) return;
      toastMessageEl.textContent = message;
      toastEl.classList.remove('hidden');
      clearTimeout(toastEl._timer);
      toastEl._timer = setTimeout(() => {
        toastEl.classList.add('hidden');
      }, 3000);
    }

    const portalTestingToggle = document.getElementById('portal-testing-toggle');
    const portalTestingStatus = document.getElementById('portal-testing-status');

    async function syncPortalTesting(method = 'GET') {
      if (!portalTestingToggle || !portalTestingStatus) return;
      portalTestingToggle.disabled = true;
      try {
        const options = method === 'PUT'
          ? { method, body: { enabled: portalTestingToggle.checked } }
          : { method, cache: 'no-store' };
        const res = await apiRequest('/api/admin/portal-testing', options);
        if (!res.ok) throw new Error('Setting unavailable');
        const data = await res.json();
        if (typeof data.enabled !== 'boolean') throw new Error('Invalid setting');
        portalTestingToggle.checked = data.enabled;
        portalTestingStatus.textContent = data.enabled ? 'Development mode enabled' : 'Development mode disabled';
        portalTestingToggle.disabled = false;
      } catch (_) {
        portalTestingStatus.textContent = 'Setting could not be verified. Reload to retry.';
        // A failed write may have committed; do not guess the persisted value.
      }
    }

    if (portalTestingToggle) {
      portalTestingToggle.addEventListener('change', () => syncPortalTesting('PUT'));
      syncPortalTesting();
    }

    // Sign out handler
    logoutBtn.addEventListener('click', async () => {
      logoutBtn.disabled = true;
      const res = await window.XeroxGoStaffSession.performLogout();
      if (res.ok && res.redirectTo) {
        window.location.replace(res.redirectTo);
        return;
      }
      logoutBtn.disabled = false;
      showToast(res.error || 'Failed to sign out. Please try again.');
    });


    let pricingController = null;

    // --- Tab Navigation ---
    function switchNavTab(tabName) {
      activeNavTab = tabName;
      [tabNavOverview, tabNavOrders, tabNavPricing, tabNavAds, tabNavStaff].forEach(btn => {
        if (btn) btn.classList.remove('active');
      });
      [viewOverview, viewOrders, viewPricing, viewAds, viewStaff].forEach(view => {
        if (view) view.classList.add('hidden');
      });

      if (tabName === 'overview') {
        if (tabNavOverview) tabNavOverview.classList.add('active');
        if (viewOverview) viewOverview.classList.remove('hidden');
        loadAnalytics();
      } else if (tabName === 'orders') {
        if (tabNavOrders) tabNavOrders.classList.add('active');
        if (viewOrders) viewOrders.classList.remove('hidden');
        loadOrders();
      } else if (tabName === 'pricing') {
        if (tabNavPricing) tabNavPricing.classList.add('active');
        if (viewPricing) viewPricing.classList.remove('hidden');
        if (pricingController) pricingController.loadPricing();
      } else if (tabName === 'ads') {
        if (tabNavAds) tabNavAds.classList.add('active');
        if (viewAds) viewAds.classList.remove('hidden');
        loadAds();
      } else if (tabName === 'staff') {
        if (tabNavStaff) tabNavStaff.classList.add('active');
        if (viewStaff) viewStaff.classList.remove('hidden');
        loadStaffAndKiosks();
      }
    }

    if (tabNavOverview) tabNavOverview.addEventListener('click', () => switchNavTab('overview'));
    if (tabNavOrders) tabNavOrders.addEventListener('click', () => switchNavTab('orders'));
    if (tabNavPricing) tabNavPricing.addEventListener('click', () => switchNavTab('pricing'));
    if (tabNavAds) tabNavAds.addEventListener('click', () => switchNavTab('ads'));
    if (tabNavStaff) tabNavStaff.addEventListener('click', () => switchNavTab('staff'));

    // ==========================================
    // 1. OVERVIEW & ANALYTICS
    // ==========================================
    const kpiRevenue = document.getElementById('kpi-revenue');
    const kpiRevenueToday = document.getElementById('kpi-revenue-today');
    const kpiRevenue7d = document.getElementById('kpi-revenue-7d');
    const kpiSheets = document.getElementById('kpi-sheets');
    const kpiBwOrders = document.getElementById('kpi-bw-orders');
    const kpiColorOrders = document.getElementById('kpi-color-orders');
    const kpiCompleted = document.getElementById('kpi-completed');
    const kpiTotalOrders = document.getElementById('kpi-total-orders');
    const kpiSuccessRate = document.getElementById('kpi-success-rate');
    const kpiAov = document.getElementById('kpi-aov');
    const analyticsChartContainer = document.getElementById('analytics-chart-container');

    async function loadAnalytics() {
      try {
        const res = await apiRequest('/api/admin/analytics?range=7d');
        if (!res.ok) throw new Error('Failed to load analytics');
        const data = await parseResponseJSON(res);

        if (kpiRevenue) kpiRevenue.textContent = `₹${(data.total_revenue_paise / 100).toLocaleString('en-IN', { minimumFractionDigits: 2 })}`;
        if (kpiRevenueToday) kpiRevenueToday.textContent = `₹${(data.revenue_today_paise / 100).toFixed(2)} today`;
        if (kpiRevenue7d) kpiRevenue7d.textContent = `₹${(data.revenue_7d_paise / 100).toFixed(2)} this week`;

        if (kpiSheets) kpiSheets.textContent = `${data.total_sheets_printed.toLocaleString()} sheets`;
        if (kpiBwOrders) kpiBwOrders.textContent = `${data.bw_orders_count} B&W`;
        if (kpiColorOrders) kpiColorOrders.textContent = `${data.color_orders_count} Color`;

        if (kpiCompleted) kpiCompleted.textContent = data.completed_orders.toLocaleString();
        if (kpiTotalOrders) kpiTotalOrders.textContent = `${data.total_orders.toLocaleString()} total attempts`;

        if (kpiSuccessRate) kpiSuccessRate.textContent = `${data.success_rate_percent.toFixed(1)}%`;
        if (kpiAov) kpiAov.textContent = `Avg ₹${(data.average_order_paise / 100).toFixed(2)} / order`;

        renderDailyChart(data.daily_trends || []);
      } catch (err) {
        if (analyticsChartContainer) {
          analyticsChartContainer.innerHTML = `<div style="text-align:center; padding:2rem; color:var(--text-muted);">Analytics loading error: ${escapeHTML(err.message)}</div>`;
        }
      }
    }

    function renderDailyChart(trends) {
      if (!analyticsChartContainer) return;
      if (!trends || trends.length === 0) {
        analyticsChartContainer.innerHTML = `<div style="text-align:center; padding:3rem; color:var(--text-muted);">No trend activity recorded yet.</div>`;
        return;
      }

      const maxRev = Math.max(...trends.map(t => t.revenue_paise / 100), 10);
      const width = 800;
      const height = 180;
      const padLeft = 45;
      const padRight = 20;
      const padTop = 20;
      const padBottom = 30;

      const innerWidth = width - padLeft - padRight;
      const innerHeight = height - padTop - padBottom;

      const pts = trends.map((t, i) => {
        const x = padLeft + (i / (trends.length - 1)) * innerWidth;
        const val = t.revenue_paise / 100;
        const y = padTop + innerHeight - (val / maxRev) * innerHeight;
        return { x, y, date: t.date, val, sheets: t.sheets_count, orders: t.order_count };
      });

      const lineD = pts.map((p, i) => `${i === 0 ? 'M' : 'L'} ${p.x.toFixed(1)} ${p.y.toFixed(1)}`).join(' ');
      const areaD = `${lineD} L ${pts[pts.length - 1].x.toFixed(1)} ${(padTop + innerHeight).toFixed(1)} L ${pts[0].x.toFixed(1)} ${(padTop + innerHeight).toFixed(1)} Z`;

      const svgHtml = `
        <svg viewBox="0 0 ${width} ${height}" style="width:100%; height:auto; overflow:visible;">
          <defs>
            <linearGradient id="chartGradient" x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" stop-color="#2563EB" stop-opacity="0.25" />
              <stop offset="100%" stop-color="#2563EB" stop-opacity="0.0" />
            </linearGradient>
          </defs>

          <!-- Horizontal Gridlines -->
          <line x1="${padLeft}" y1="${padTop}" x2="${width - padRight}" y2="${padTop}" stroke="#E2E8F0" stroke-dasharray="3,3" />
          <line x1="${padLeft}" y1="${padTop + innerHeight * 0.5}" x2="${width - padRight}" y2="${padTop + innerHeight * 0.5}" stroke="#E2E8F0" stroke-dasharray="3,3" />
          <line x1="${padLeft}" y1="${padTop + innerHeight}" x2="${width - padRight}" y2="${padTop + innerHeight}" stroke="#CBD5E1" />

          <!-- Y-Axis Labels -->
          <text x="${padLeft - 8}" y="${padTop + 4}" fill="#94A3B8" font-size="10" text-anchor="end" font-weight="600">₹${maxRev.toFixed(0)}</text>
          <text x="${padLeft - 8}" y="${padTop + innerHeight * 0.5 + 4}" fill="#94A3B8" font-size="10" text-anchor="end" font-weight="600">₹${(maxRev * 0.5).toFixed(0)}</text>
          <text x="${padLeft - 8}" y="${padTop + innerHeight + 4}" fill="#94A3B8" font-size="10" text-anchor="end" font-weight="600">₹0</text>

          <!-- Area & Line -->
          <path d="${areaD}" fill="url(#chartGradient)" />
          <path d="${lineD}" fill="none" stroke="#2563EB" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round" />

          <!-- Data Points & X-Labels -->
          ${pts.map(p => `
            <circle cx="${p.x.toFixed(1)}" cy="${p.y.toFixed(1)}" r="4.5" fill="#FFFFFF" stroke="#2563EB" stroke-width="2.5">
              <title>${p.date}: ₹${p.val.toFixed(2)} (${p.sheets} sheets, ${p.orders} jobs)</title>
            </circle>
            <text x="${p.x.toFixed(1)}" y="${height - 6}" fill="#64748B" font-size="10" text-anchor="middle" font-weight="600">
              ${p.date.slice(5)}
            </text>
          `).join('')}
        </svg>
      `;

      analyticsChartContainer.innerHTML = svgHtml;
    }

    // ==========================================
    // 2. ORDER HISTORY & INSPECTION
    // ==========================================
    const ordersSearchInput = document.getElementById('orders-search-input');
    const ordersStatusFilter = document.getElementById('orders-status-filter');
    const ordersRefreshBtn = document.getElementById('orders-refresh-btn');
    const ordersExportBtn = document.getElementById('orders-export-btn');
    const ordersTableBody = document.getElementById('orders-table-body');
    const ordersCountText = document.getElementById('orders-count-text');
    const ordersPrevBtn = document.getElementById('orders-prev-btn');
    const ordersNextBtn = document.getElementById('orders-next-btn');

    const orderModal = document.getElementById('order-modal');
    const orderModalCloseBtn = document.getElementById('order-modal-close-btn');
    const orderModalBody = document.getElementById('order-modal-body');

    const ordersRequestFence = createOrdersRequestFence();
    let searchDebounceTimer = null;
    if (ordersSearchInput) {
      ordersSearchInput.addEventListener('input', () => {
        clearTimeout(searchDebounceTimer);
        ordersRequestFence.invalidate();
        ordersFilter.search = ordersSearchInput.value.trim();
        ordersFilter.page = 0;
        searchDebounceTimer = setTimeout(loadOrders, 300);
      });
    }

    if (ordersStatusFilter) {
      ordersStatusFilter.addEventListener('change', () => {
        ordersFilter.status = ordersStatusFilter.value;
        ordersFilter.page = 0;
        loadOrders();
      });
    }

    if (ordersRefreshBtn) {
      ordersRefreshBtn.addEventListener('click', () => loadOrders());
    }

    if (ordersPrevBtn) {
      ordersPrevBtn.addEventListener('click', () => {
        if (ordersFilter.page > 0) {
          ordersFilter.page--;
          loadOrders();
        }
      });
    }

    if (ordersNextBtn) {
      ordersNextBtn.addEventListener('click', () => {
        if ((ordersFilter.page + 1) * ordersFilter.limit < ordersFilter.total) {
          ordersFilter.page++;
          loadOrders();
        }
      });
    }

    if (ordersExportBtn) {
      ordersExportBtn.addEventListener('click', async () => {
        try {
          showToast('Preparing CSV export...');
          const res = await apiRequest('/api/admin/orders/export');
          if (!res.ok) throw new Error('Export failed');
          const blob = await res.blob();
          const url = window.URL.createObjectURL(blob);
          const a = document.createElement('a');
          a.href = url;
          a.download = `xeroxgo-orders-${new Date().toISOString().slice(0, 10)}.csv`;
          document.body.appendChild(a);
          a.click();
          a.remove();
          window.URL.revokeObjectURL(url);
          showToast('CSV downloaded');
        } catch (err) {
          alert('Export error: ' + err.message);
        }
      });
    }

    if (orderModalCloseBtn && orderModal) {
      orderModalCloseBtn.addEventListener('click', () => orderModal.classList.add('hidden'));
      orderModal.addEventListener('click', (e) => {
        if (e.target === orderModal) orderModal.classList.add('hidden');
      });
    }

    let loadedOrdersMap = {};

    async function loadOrders() {
      if (!ordersTableBody) return;
      ordersTableBody.innerHTML = `<tr><td colspan="8" style="text-align:center; padding:2rem; color:var(--text-muted);"><div class="spinner" style="margin:0 auto 0.75rem;"></div>Loading orders...</td></tr>`;

      clearTimeout(searchDebounceTimer);
      const { page, limit, status, search } = ordersFilter;
      const offset = page * limit;
      const query = new URLSearchParams({ limit: String(limit), offset: String(offset), status, search });
      await ordersRequestFence.load(async () => {
        const res = await apiRequest(`/api/admin/orders?${query.toString()}`);
        if (!res.ok) throw new Error('Failed to load orders');
        return parseResponseJSON(res);
      }, (data) => {
        const orders = data.orders || [];
        ordersFilter.total = data.total || 0;
        loadedOrdersMap = {};

        if (ordersCountText) {
          const from = ordersFilter.total === 0 ? 0 : offset + 1;
          const to = Math.min(offset + orders.length, ordersFilter.total);
          ordersCountText.textContent = `Showing ${from}–${to} of ${ordersFilter.total} orders`;
        }

        if (ordersPrevBtn) ordersPrevBtn.disabled = page === 0;
        if (ordersNextBtn) ordersNextBtn.disabled = (page + 1) * limit >= ordersFilter.total;

        if (orders.length === 0) {
          ordersTableBody.innerHTML = `<tr><td colspan="8" style="text-align:center; padding:3rem 1rem; color:var(--text-muted);">No matching orders found.</td></tr>`;
          return;
        }

        ordersTableBody.innerHTML = orders.map(ord => {
          loadedOrdersMap[ord.order_id] = ord;
          const isColor = ord.color_mode === 'COLOR';
          const isCompleted = ord.status === 'COMPLETED';
          const isFailed = ord.status === 'FAILED_REFUNDABLE' || ord.status === 'PAUSED_ERROR';
          const isPrinting = ord.status === 'PRINTING' || ord.status === 'SPOOLING';

          let statusClass = 'badge-status-pending';
          if (isCompleted) statusClass = 'badge-status-completed';
          else if (isFailed) statusClass = 'badge-status-failed';
          else if (isPrinting) statusClass = 'badge-status-printing';

          const dateStr = new Date(ord.created_at).toLocaleString('en-IN', {
            month: 'short',
            day: 'numeric',
            hour: '2-digit',
            minute: '2-digit'
          });

          return `
            <tr>
              <td style="font-family:monospace; font-weight:600; font-size:0.8125rem;">${escapeHTML(ord.order_id)}</td>
              <td><span style="font-weight:700; color:var(--primary); font-family:monospace;">${escapeHTML(ord.display_code)}</span></td>
              <td style="color:var(--text-muted);">${dateStr}</td>
              <td>
                <span class="badge-tag" style="background:${isColor ? '#FEF3C7; color:#B45309;' : '#F1F5F9; color:#475569;'} font-size:0.75rem;">
                  ${isColor ? 'Color' : 'B&W'}
                </span>
              </td>
              <td>${ord.total_pages} pages (${ord.total_sheets} sheets)</td>
              <td style="font-weight:700;">₹${(ord.price_paise / 100).toFixed(2)}</td>
              <td><span class="badge-status ${statusClass}">${escapeHTML(ord.status)}</span></td>
              <td style="text-align:right;">
                <button class="btn-secondary btn-inspect-order" data-id="${ord.order_id}" type="button" style="padding:0.3rem 0.65rem; font-size:0.78rem;">
                  Inspect
                </button>
              </td>
            </tr>
          `;
        }).join('');

        ordersTableBody.querySelectorAll('.btn-inspect-order').forEach(btn => {
          btn.addEventListener('click', () => {
            const id = btn.dataset.id;
            const ord = loadedOrdersMap[id];
            if (ord) openOrderDetails(ord);
          });
        });

      }, (err) => {
        ordersTableBody.innerHTML = `<tr><td colspan="8" style="text-align:center; padding:2rem; color:var(--danger);">Error: ${escapeHTML(err.message)}</td></tr>`;
      });
    }

    function openOrderDetails(ord) {
      if (!orderModal || !orderModalBody) return;
      const amount = (ord.price_paise / 100).toFixed(2);
      const isColor = ord.color_mode === 'COLOR';

      orderModalBody.innerHTML = `
        <div style="display:grid; grid-template-columns:1fr 1fr; gap:0.75rem; padding-bottom:0.75rem; border-bottom:1px solid var(--border);">
          <div>
            <span style="font-size:0.75rem; color:var(--text-muted); display:block;">Order ID</span>
            <span style="font-family:monospace; font-weight:600;">${escapeHTML(ord.order_id)}</span>
          </div>
          <div>
            <span style="font-size:0.75rem; color:var(--text-muted); display:block;">Display Code</span>
            <span style="font-family:monospace; font-weight:800; font-size:1.1rem; color:var(--primary);">${escapeHTML(ord.display_code)}</span>
          </div>
        </div>

        <div style="display:grid; grid-template-columns:1fr 1fr; gap:0.75rem; padding-bottom:0.75rem; border-bottom:1px solid var(--border);">
          <div>
            <span style="font-size:0.75rem; color:var(--text-muted); display:block;">Job ID</span>
            <span style="font-family:monospace;">${escapeHTML(ord.job_id)}</span>
          </div>
          <div>
            <span style="font-size:0.75rem; color:var(--text-muted); display:block;">Kiosk</span>
            <span style="font-weight:600;">${escapeHTML(ord.kiosk_id)}</span>
          </div>
        </div>

        <div style="display:grid; grid-template-columns:1fr 1fr 1fr; gap:0.75rem; padding-bottom:0.75rem; border-bottom:1px solid var(--border);">
          <div>
            <span style="font-size:0.75rem; color:var(--text-muted); display:block;">Print Mode</span>
            <span style="font-weight:600;">${isColor ? 'Color' : 'Monochrome'}</span>
          </div>
          <div>
            <span style="font-size:0.75rem; color:var(--text-muted); display:block;">Pages / Sheets</span>
            <span style="font-weight:600;">${ord.total_pages} / ${ord.total_sheets}</span>
          </div>
          <div>
            <span style="font-size:0.75rem; color:var(--text-muted); display:block;">Duplex</span>
            <span style="font-weight:600;">${escapeHTML(ord.duplex)}</span>
          </div>
        </div>

        <div style="display:grid; grid-template-columns:1fr 1fr; gap:0.75rem; padding-bottom:0.75rem; border-bottom:1px solid var(--border);">
          <div>
            <span style="font-size:0.75rem; color:var(--text-muted); display:block;">Amount Charged</span>
            <span style="font-weight:800; font-size:1.2rem; color:var(--text-main);">₹${amount}</span>
          </div>
          <div>
            <span style="font-size:0.75rem; color:var(--text-muted); display:block;">Status</span>
            <span style="font-weight:700;">${escapeHTML(ord.status)}</span>
          </div>
        </div>

        ${ord.error_reason ? `
          <div style="padding:0.75rem; background:var(--danger-bg); border-radius:var(--radius-sm); border:1px solid #FECACA; color:var(--danger);">
            <strong>Error Message:</strong> ${escapeHTML(ord.error_reason)}
          </div>
        ` : ''}

        <div style="font-size:0.75rem; color:var(--text-muted); margin-top:0.5rem;">
          Created: ${new Date(ord.created_at).toUTCString()}
        </div>
      `;

      orderModal.classList.remove('hidden');
    }

    // ==========================================
    // 3. PRICING CONTROLLER & COST ESTIMATOR
    // ==========================================
    pricingController = initPricingController({
      document,
      apiRequest,
      showToast,
      alert: (typeof alert !== 'undefined' ? alert : () => {})
    });

    // ==========================================
    // 4. PROMOTIONAL ADS & SIMULATOR
    // ==========================================
    const SYSTEM_DEFAULT_CARDS = [
      {
        id: 'ad-quick-easy',
        title: 'Quick & Easy',
        description: 'Direct UPI payment. No coins, no cash needed.',
        type: 'gradient',
        gradient_c0: '#1E3A8A',
        gradient_c1: '#2563EB',
        gradient_c2: '#4F46E5'
      },
      {
        id: 'ad-high-quality',
        title: 'High Quality Prints',
        description: 'Crisp laser documents ready in seconds.',
        type: 'gradient',
        gradient_c0: '#065F46',
        gradient_c1: '#10B981',
        gradient_c2: '#059669'
      },
      {
        id: 'ad-skip-queue',
        title: 'Skip the Xerox Line',
        description: 'Upload right from your phone and collect instantly.',
        type: 'gradient',
        gradient_c0: '#581C87',
        gradient_c1: '#7C3AED',
        gradient_c2: '#D97706'
      }
    ];

    const adListEl = document.getElementById('ad-list');
    const createAdBtn = document.getElementById('create-ad-btn');

    const tabMobileBtn = document.getElementById('tab-mobile');
    const tabKioskBtn = document.getElementById('tab-kiosk');
    const mobilePreviewContainer = document.getElementById('mobile-preview-container');
    const kioskPreviewContainer = document.getElementById('kiosk-preview-container');

    const mobileSlidePreview = document.getElementById('mobile-slide-preview');
    const mobilePreviewTitle = document.getElementById('mobile-preview-title');
    const mobilePreviewDesc = document.getElementById('mobile-preview-desc');
    const mobilePreviewDots = document.getElementById('mobile-preview-dots');

    const kioskSlidePreview = document.getElementById('kiosk-slide-preview');
    const kioskPreviewTitle = document.getElementById('kiosk-preview-title');
    const kioskPreviewDesc = document.getElementById('kiosk-preview-desc');

    const adModal = document.getElementById('ad-modal');
    const modalHeading = document.getElementById('modal-heading');
    const modalCloseBtn = document.getElementById('modal-close-btn');
    const modalCancelBtn = document.getElementById('modal-cancel-btn');
    const adForm = document.getElementById('ad-form');
    const adIdInput = document.getElementById('ad-id');
    const adTitleInput = document.getElementById('ad-title');
    const adLinkInput = document.getElementById('ad-link');
    const adIsActiveInput = document.getElementById('ad-is-active');

    const adMobileImageFile = document.getElementById('ad-mobile-image-file');
    const uploadMobileImageBtn = document.getElementById('upload-mobile-image-btn');
    const mobileImagePreviewThumb = document.getElementById('mobile-image-preview-thumb');
    const adMobileImageUrlInput = document.getElementById('ad-mobile-image-url');

    const adKioskImageFile = document.getElementById('ad-kiosk-image-file');
    const uploadKioskImageBtn = document.getElementById('upload-kiosk-image-btn');
    const kioskImagePreviewThumb = document.getElementById('kiosk-image-preview-thumb');
    const adKioskImageUrlInput = document.getElementById('ad-kiosk-image-url');

    async function loadAds() {
      if (!adListEl) return;
      try {
        const res = await apiRequest('/api/admin/ads');
        if (!res.ok) throw new Error('Failed to load ads');
        const data = await parseResponseJSON(res);
        ads = Array.isArray(data) ? data : (data.ads || []);
        renderAdList();
        initPreviewCarousel();
      } catch (err) {
        adListEl.innerHTML = `
          <div style="text-align:center; padding:2rem; color:var(--danger);">
            Error loading ads: ${escapeHTML(err.message)}
            <br><button class="btn-secondary" style="margin-top:1rem;" onclick="location.reload()">Retry</button>
          </div>`;
      }
    }

    function renderAdList() {
      if (!adListEl) return;
      if (!ads || ads.length === 0) {
        adListEl.innerHTML = `
          <div class="ad-empty-box">
            <p style="font-size:0.95rem; font-weight:600; color:var(--text-main); margin-bottom:1rem;">No ads configured</p>
            <button class="btn-primary" type="button" onclick="document.getElementById('create-ad-btn').click()" style="margin:0 auto;">
              + New Ad
            </button>
          </div>`;
        return;
      }

      adListEl.innerHTML = ads.map((ad, idx) => {
        const thumbURL = ad.kiosk_image_url || ad.mobile_image_url || '';
        const bgStyle = thumbURL
          ? `background: url('${escapeHTML(thumbURL)}') center/cover no-repeat;`
          : 'background: #E2E8F0; color: #64748B;';
        const hasBothArtworks = Boolean(ad.mobile_image_url && ad.kiosk_image_url);

        return `
          <div class="ad-card-item ${ad.is_active ? '' : 'inactive'}" data-id="${ad.id}" data-index="${idx}">
            <div class="ad-drag-handle" title="Reorder">
              <div style="display:flex; flex-direction:column; gap:2px;">
                <button class="btn-move-up btn-icon" style="width:24px; height:20px; font-size:10px; border:none;" data-index="${idx}" ${idx === 0 ? 'disabled style="opacity:0.2"' : ''}>▲</button>
                <button class="btn-move-down btn-icon" style="width:24px; height:20px; font-size:10px; border:none;" data-index="${idx}" ${idx === ads.length - 1 ? 'disabled style="opacity:0.2"' : ''}>▼</button>
              </div>
            </div>

            <div class="ad-swatch-thumb" style="${bgStyle}">
              ${thumbURL ? '<span style="background:rgba(0,0,0,0.4); padding:2px 6px; border-radius:4px; font-size:9px;">IMG</span>' : '<span style="font-size:10px;">DRAFT</span>'}
            </div>

            <div class="ad-info">
              <div class="ad-info-title">${escapeHTML(ad.title)}</div>
              <div class="ad-badges">
                <span class="badge-tag badge-image">${ad.mobile_image_url ? 'Mobile ✓' : 'Mobile —'}</span>
                <span class="badge-tag badge-image">${ad.kiosk_image_url ? 'Kiosk ✓' : 'Kiosk —'}</span>
                ${ad.link_url ? `<span class="badge-tag" style="background:#F1F5F9; color:#475569;" title="${escapeHTML(ad.link_url)}">Link</span>` : ''}
                ${ad.is_active ? '<span class="badge-tag" style="background:#ECFDF5; color:#065F46;">Active</span>' : `<span class="badge-tag" style="background:#FEF2F2; color:#991B1B;">${hasBothArtworks ? 'Disabled' : 'Draft'}</span>`}
              </div>
            </div>

            <div class="ad-controls">
              <label class="switch" title="Toggle active status">
                <input type="checkbox" class="toggle-active" data-id="${ad.id}" ${ad.is_active ? 'checked' : ''} />
                <span class="slider"></span>
              </label>
              <button class="btn-icon btn-edit" title="Edit" data-id="${ad.id}">
                <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M11 4H4a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-7"/><path d="M18.5 2.5a2.121 2.121 0 0 1 3 3L12 15l-4 1 1-4 9.5-9.5z"/></svg>
              </button>
              <button class="btn-icon delete btn-delete" title="Delete" data-id="${ad.id}">
                <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="3 6 5 6 21 6"/><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/></svg>
              </button>
            </div>
          </div>
        `;
      }).join('');

      // Wire active toggle listeners
      adListEl.querySelectorAll('.toggle-active').forEach(chk => {
        chk.addEventListener('change', async (e) => {
          const id = e.target.dataset.id;
          const active = e.target.checked;
          await updateAdActiveState(id, active);
        });
      });

      // Wire edit buttons
      adListEl.querySelectorAll('.btn-edit').forEach(btn => {
        btn.addEventListener('click', () => {
          const id = btn.dataset.id;
          const ad = ads.find(a => a.id === id);
          if (ad) openEditModal(ad);
        });
      });

      // Wire delete buttons
      adListEl.querySelectorAll('.btn-delete').forEach(btn => {
        btn.addEventListener('click', async () => {
          const id = btn.dataset.id;
          const ad = ads.find(a => a.id === id);
          if (ad && confirm(`Delete ad "${ad.title}"?`)) {
            await deleteAd(id);
          }
        });
      });

      // Wire move up
      adListEl.querySelectorAll('.btn-move-up').forEach(btn => {
        btn.addEventListener('click', async () => {
          const idx = parseInt(btn.dataset.index, 10);
          if (idx > 0) {
            const temp = ads[idx];
            ads[idx] = ads[idx - 1];
            ads[idx - 1] = temp;
            await saveReorder();
          }
        });
      });

      // Wire move down
      adListEl.querySelectorAll('.btn-move-down').forEach(btn => {
        btn.addEventListener('click', async () => {
          const idx = parseInt(btn.dataset.index, 10);
          if (idx < ads.length - 1) {
            const temp = ads[idx];
            ads[idx] = ads[idx + 1];
            ads[idx + 1] = temp;
            await saveReorder();
          }
        });
      });
    }

    async function updateAdActiveState(id, isActive) {
      try {
        const ad = ads.find(a => a.id === id);
        if (!ad) return;
        if (isActive && (!ad.mobile_image_url || !ad.kiosk_image_url)) {
          showToast('Upload both mobile and kiosk artwork before activating');
          renderAdList();
          return;
        }
        const payload = {
          id: ad.id,
          title: ad.title,
          mobile_image_url: ad.mobile_image_url || '',
          kiosk_image_url: ad.kiosk_image_url || '',
          link_url: ad.link_url || '',
          sort_order: ad.sort_order || 0,
          is_active: isActive
        };

        const res = await apiRequest(`/api/admin/ads/${encodeURIComponent(id)}`, {
          method: 'PUT',
          body: payload
        });

        if (!res.ok) throw new Error('Failed to update status');
        ad.is_active = isActive;
        showToast('Ad updated');
        renderAdList();
        initPreviewCarousel();
      } catch (err) {
        showToast('Error: ' + err.message);
        await loadAds();
      }
    }

    async function deleteAd(id) {
      try {
        const res = await apiRequest(`/api/admin/ads/${encodeURIComponent(id)}`, {
          method: 'DELETE'
        });
        if (!res.ok) throw new Error('Failed to delete ad');
        showToast('Ad deleted');
        await loadAds();
      } catch (err) {
        showToast('Error: ' + err.message);
      }
    }

    async function saveReorder() {
      try {
        const order = ads.map(a => a.id);
        const res = await apiRequest('/api/admin/ads/reorder', {
          method: 'POST',
          body: { order }
        });
        if (!res.ok) throw new Error('Failed to save order');
        showToast('Order saved');
        renderAdList();
        initPreviewCarousel();
      } catch (err) {
        showToast('Error: ' + err.message);
        await loadAds();
      }
    }

    // --- Preview Simulator ---
    if (tabMobileBtn && tabKioskBtn) {
      tabMobileBtn.addEventListener('click', () => {
        activePreviewTab = 'mobile';
        tabMobileBtn.classList.add('active');
        tabKioskBtn.classList.remove('active');
        mobilePreviewContainer.classList.remove('hidden');
        kioskPreviewContainer.classList.add('hidden');
      });

      tabKioskBtn.addEventListener('click', () => {
        activePreviewTab = 'kiosk';
        tabKioskBtn.classList.add('active');
        tabMobileBtn.classList.remove('active');
        kioskPreviewContainer.classList.remove('hidden');
        mobilePreviewContainer.classList.add('hidden');
      });
    }

    function initPreviewCarousel() {
      if (previewTimer) clearInterval(previewTimer);
      const activeCustomAds = ads.filter(a => a.is_active);
      const displayAds = activeCustomAds.length > 0 ? activeCustomAds : SYSTEM_DEFAULT_CARDS;

      currentPreviewIdx = 0;
      renderPreviewSlide(displayAds[currentPreviewIdx]);

      if (displayAds.length > 1) {
        previewTimer = setInterval(() => {
          if (!isEditingInModal) {
            currentPreviewIdx = (currentPreviewIdx + 1) % displayAds.length;
            renderPreviewSlide(displayAds[currentPreviewIdx]);
          }
        }, 5000);
      }
    }

    function renderPreviewSlide(ad) {
      if (!ad) return;
      const isSystemGradient = ad.type === 'gradient';
      if (isSystemGradient) {
        const gradBg = `linear-gradient(135deg, ${ad.gradient_c0 || '#1E3A8A'} 0%, ${ad.gradient_c1 || '#2563EB'} 50%, ${ad.gradient_c2 || '#4F46E5'} 100%)`;
        if (mobileSlidePreview) {
          mobileSlidePreview.style.background = gradBg;
          if (mobilePreviewTitle) mobilePreviewTitle.textContent = ad.title || '';
          if (mobilePreviewDesc) mobilePreviewDesc.textContent = ad.description || '';
        }
        if (kioskSlidePreview) {
          kioskSlidePreview.style.background = gradBg;
          if (kioskPreviewTitle) kioskPreviewTitle.textContent = ad.title || '';
          if (kioskPreviewDesc) kioskPreviewDesc.textContent = ad.description || '';
        }
      } else {
        if (mobileSlidePreview) {
          mobileSlidePreview.style.background = ad.mobile_image_url
            ? `url('${ad.mobile_image_url}') center/cover no-repeat`
            : 'linear-gradient(135deg, #334155 0%, #475569 100%)';
          if (mobilePreviewTitle) mobilePreviewTitle.textContent = '';
          if (mobilePreviewDesc) mobilePreviewDesc.textContent = ad.mobile_image_url ? '' : 'Mobile artwork pending';
        }
        if (kioskSlidePreview) {
          kioskSlidePreview.style.background = ad.kiosk_image_url
            ? `url('${ad.kiosk_image_url}') center/cover no-repeat`
            : 'linear-gradient(135deg, #334155 0%, #475569 100%)';
          if (kioskPreviewTitle) kioskPreviewTitle.textContent = '';
          if (kioskPreviewDesc) kioskPreviewDesc.textContent = ad.kiosk_image_url ? '' : 'Kiosk artwork pending';
        }
      }

      const activeCustomAds = ads.filter(a => a.is_active);
      const displayAds = activeCustomAds.length > 0 ? activeCustomAds : SYSTEM_DEFAULT_CARDS;
      if (mobilePreviewDots) {
        mobilePreviewDots.innerHTML = displayAds.map((_, i) =>
          `<span class="preview-dot ${i === currentPreviewIdx ? 'active' : ''}"></span>`
        ).join('');
      }
    }

    function setArtworkThumb(urlInput, thumbEl, url) {
      if (urlInput) urlInput.value = url || '';
      if (thumbEl) {
        if (url) {
          thumbEl.style.backgroundImage = `url('${url}')`;
          thumbEl.textContent = '';
        } else {
          thumbEl.style.backgroundImage = '';
          thumbEl.textContent = 'No file';
        }
      }
    }

    // Modal Form handlers
    function openCreateModal() {
      isEditingInModal = true;
      adEditorState.openCreate();
      syncSaveButtonUploadLock();
      if (modalHeading) modalHeading.textContent = 'New Ad';
      if (adIdInput) adIdInput.value = '';
      if (adTitleInput) adTitleInput.value = '';
      if (adLinkInput) adLinkInput.value = '';
      if (adIsActiveInput) adIsActiveInput.checked = false;

      setArtworkThumb(adMobileImageUrlInput, mobileImagePreviewThumb, '');
      setArtworkThumb(adKioskImageUrlInput, kioskImagePreviewThumb, '');

      if (adModal) adModal.classList.remove('hidden');
      syncFormToLivePreview();
      if (adTitleInput) adTitleInput.focus();
    }

    function openEditModal(ad) {
      isEditingInModal = true;
      adEditorState.openEdit(ad);
      syncSaveButtonUploadLock();
      if (modalHeading) modalHeading.textContent = 'Edit Ad';
      if (adIdInput) adIdInput.value = ad.id;
      if (adTitleInput) adTitleInput.value = ad.title;
      if (adLinkInput) adLinkInput.value = ad.link_url || '';
      if (adIsActiveInput) adIsActiveInput.checked = Boolean(ad.is_active);

      setArtworkThumb(adMobileImageUrlInput, mobileImagePreviewThumb, ad.mobile_image_url || '');
      setArtworkThumb(adKioskImageUrlInput, kioskImagePreviewThumb, ad.kiosk_image_url || '');

      if (adModal) adModal.classList.remove('hidden');
      syncFormToLivePreview();
    }

    function closeModal() {
      isEditingInModal = false;
      adEditorState.close();
      syncSaveButtonUploadLock();
      if (adModal) adModal.classList.add('hidden');
      initPreviewCarousel();
    }

    if (createAdBtn) createAdBtn.addEventListener('click', openCreateModal);
    if (modalCloseBtn) modalCloseBtn.addEventListener('click', closeModal);
    if (modalCancelBtn) modalCancelBtn.addEventListener('click', closeModal);
    if (adModal) {
      adModal.addEventListener('click', (e) => {
        if (e.target === adModal) closeModal();
      });
    }

    if (adTitleInput) adTitleInput.addEventListener('input', syncFormToLivePreview);

    function syncFormToLivePreview() {
      const liveAd = {
        title: (adTitleInput && adTitleInput.value.trim()) || '',
        mobile_image_url: (adMobileImageUrlInput && adMobileImageUrlInput.value) || '',
        kiosk_image_url: (adKioskImageUrlInput && adKioskImageUrlInput.value) || ''
      };
      renderPreviewSlide(liveAd);
    }

    function wireArtworkUpload(btn, fileInput, urlInput, thumbEl, defaultLabel) {
      if (!btn || !fileInput) return;
      btn.addEventListener('click', () => fileInput.click());
      fileInput.addEventListener('change', async () => {
        const file = fileInput.files[0];
        if (!file) return;

        if (file.size > 5 * 1024 * 1024) {
          alert('File size exceeds 5MB limit.');
          return;
        }

        const formData = new FormData();
        formData.append('image', file);

        btn.disabled = true;
        btn.textContent = 'Uploading...';

        await executeAdArtworkUpload({
          editorState: adEditorState,
          uploadFn: () => apiRequest('/api/admin/upload-image', {
            method: 'POST',
            body: formData
          }),
          parseJSON: parseResponseJSON,
          onStateChange: syncSaveButtonUploadLock,
          onSuccess: (data) => {
            setArtworkThumb(urlInput, thumbEl, data.image_url);
            syncFormToLivePreview();
            showToast('Image uploaded');
          },
          onError: (err) => {
            alert('Upload error: ' + err.message);
          }
        });

        btn.disabled = false;
        btn.textContent = defaultLabel;
      });
    }

    wireArtworkUpload(uploadMobileImageBtn, adMobileImageFile, adMobileImageUrlInput, mobileImagePreviewThumb, 'Choose Mobile Artwork...');
    wireArtworkUpload(uploadKioskImageBtn, adKioskImageFile, adKioskImageUrlInput, kioskImagePreviewThumb, 'Choose Kiosk Artwork...');

    if (adForm) {
      adForm.addEventListener('submit', async (e) => {
        e.preventDefault();
        if (!adEditorState.canSave()) {
          alert('Please wait for artwork uploads to finish before saving.');
          return;
        }
        const saveBtn = document.getElementById('modal-save-btn');
        if (saveBtn) {
          saveBtn.disabled = true;
          saveBtn.textContent = 'Saving...';
        }

        const id = adIdInput.value;
        const payload = adEditorState.buildSavePayload({
          title: adTitleInput.value.trim(),
          mobile_image_url: (adMobileImageUrlInput && adMobileImageUrlInput.value.trim()) || '',
          kiosk_image_url: (adKioskImageUrlInput && adKioskImageUrlInput.value.trim()) || '',
          link_url: adLinkInput.value.trim(),
          is_active: adIsActiveInput.checked
        });

        if (payload.is_active && (!payload.mobile_image_url || !payload.kiosk_image_url)) {
          alert('Both mobile artwork and kiosk artwork are required before activating an advertisement.');
          if (saveBtn) {
            saveBtn.disabled = false;
            saveBtn.textContent = 'Save';
          }
          return;
        }

        try {
          let res;
          if (id) {
            payload.id = id;
            res = await apiRequest(`/api/admin/ads/${encodeURIComponent(id)}`, {
              method: 'PUT',
              body: payload
            });
          } else {
            res = await apiRequest('/api/admin/ads', {
              method: 'POST',
              body: payload
            });
          }

          const data = await parseResponseJSON(res);
          if (!res.ok) throw new Error(data.error || 'Failed to save ad');

          closeModal();
          showToast('Ad saved');
          await loadAds();
        } catch (err) {
          alert('Error saving ad: ' + err.message);
        } finally {
          if (saveBtn) {
            saveBtn.disabled = false;
            saveBtn.textContent = 'Save';
          }
        }
      });
    }

    // ==========================================
    // 5. STAFF & KIOSK REGISTRY
    // ==========================================
    let registeredKiosks = [];
    let staffUsersList = [];
    let editingKioskId = null;

    const kioskForm = document.getElementById('kiosk-form');
    const kioskFormHeading = document.getElementById('kiosk-form-heading');
    const kioskIdInput = document.getElementById('kiosk-id-input');
    const kioskNameInput = document.getElementById('kiosk-name-input');
    const kioskLocationInput = document.getElementById('kiosk-location-input');
    const kioskEnabledToggle = document.getElementById('kiosk-enabled-toggle');
    const kioskSaveBtn = document.getElementById('kiosk-save-btn');
    const kioskCancelEditBtn = document.getElementById('kiosk-cancel-edit-btn');
    const kiosksTableBody = document.getElementById('kiosks-table-body');

    const staffCreateForm = document.getElementById('staff-create-form');
    const staffUsernameInput = document.getElementById('staff-username-input');
    const staffPasswordInput = document.getElementById('staff-password-input');
    const staffRoleSelect = document.getElementById('staff-role-select');
    const staffTableBody = document.getElementById('staff-table-body');

    const staffResetModal = document.getElementById('staff-reset-modal');
    const staffResetForm = document.getElementById('staff-reset-form');
    const staffResetUsernameInput = document.getElementById('staff-reset-username');
    const staffResetUsernameLabel = document.getElementById('staff-reset-username-label');
    const staffResetPasswordInput = document.getElementById('staff-reset-password-input');
    const staffResetCloseBtn = document.getElementById('staff-reset-close-btn');
    const staffResetCancelBtn = document.getElementById('staff-reset-cancel-btn');

    const staffKiosksModal = document.getElementById('staff-kiosks-modal');
    const staffKiosksForm = document.getElementById('staff-kiosks-form');
    const staffKiosksUsernameInput = document.getElementById('staff-kiosks-username');
    const staffKiosksUsernameLabel = document.getElementById('staff-kiosks-username-label');
    const staffKiosksChecklist = document.getElementById('staff-kiosks-checklist');
    const staffKiosksCloseBtn = document.getElementById('staff-kiosks-close-btn');
    const staffKiosksCancelBtn = document.getElementById('staff-kiosks-cancel-btn');

    function resetKioskForm() {
      editingKioskId = null;
      if (kioskFormHeading) kioskFormHeading.textContent = 'Register Kiosk';
      if (kioskIdInput) {
        kioskIdInput.value = '';
        kioskIdInput.disabled = false;
      }
      if (kioskNameInput) kioskNameInput.value = '';
      if (kioskLocationInput) kioskLocationInput.value = '';
      if (kioskEnabledToggle) kioskEnabledToggle.checked = true;
      if (kioskSaveBtn) kioskSaveBtn.textContent = 'Register Kiosk';
      if (kioskCancelEditBtn) kioskCancelEditBtn.classList.add('hidden');
    }

    if (kioskCancelEditBtn) {
      kioskCancelEditBtn.addEventListener('click', resetKioskForm);
    }

    async function loadStaffAndKiosks() {
      try {
        const [kiosksRes, staffRes] = await Promise.all([
          apiRequest('/api/admin/kiosks'),
          apiRequest('/api/admin/staff')
        ]);
        if (kiosksRes.ok) {
          const kData = await parseResponseJSON(kiosksRes);
          registeredKiosks = kData.kiosks || [];
          renderKiosksTable();
        }
        if (staffRes.ok) {
          const sData = await parseResponseJSON(staffRes);
          staffUsersList = sData.staff || [];
          renderStaffTable();
        }
      } catch (err) {
        showToast('Failed to load staff & kiosks');
      }
    }

    function renderKiosksTable() {
      if (!kiosksTableBody) return;
      if (registeredKiosks.length === 0) {
        kiosksTableBody.innerHTML = '<tr><td colspan="5" style="text-align:center; color:var(--text-muted); padding:1.5rem;">No kiosks registered yet.</td></tr>';
        return;
      }
      kiosksTableBody.innerHTML = registeredKiosks.map(k => `
        <tr>
          <td style="font-family:monospace; font-weight:600;">${escapeHTML(k.kiosk_id)}</td>
          <td>${escapeHTML(k.display_name)}</td>
          <td>${escapeHTML(k.location || '—')}</td>
          <td><span class="badge ${k.enabled ? 'badge-success' : 'badge-neutral'}">${k.enabled ? 'Enabled' : 'Disabled'}</span></td>
          <td>
            <button type="button" class="btn-secondary btn-edit-kiosk" data-kiosk-id="${escapeHTML(k.kiosk_id)}" style="font-size:0.75rem; padding:0.3rem 0.65rem;">Edit</button>
          </td>
        </tr>
      `).join('');

      kiosksTableBody.querySelectorAll('.btn-edit-kiosk').forEach(btn => {
        btn.addEventListener('click', () => {
          const kid = btn.getAttribute('data-kiosk-id');
          const k = registeredKiosks.find(item => item.kiosk_id === kid);
          if (!k) return;
          editingKioskId = k.kiosk_id;
          if (kioskFormHeading) kioskFormHeading.textContent = 'Edit Kiosk';
          if (kioskIdInput) {
            kioskIdInput.value = k.kiosk_id;
            kioskIdInput.disabled = true;
          }
          if (kioskNameInput) kioskNameInput.value = k.display_name;
          if (kioskLocationInput) kioskLocationInput.value = k.location || '';
          if (kioskEnabledToggle) kioskEnabledToggle.checked = !!k.enabled;
          if (kioskSaveBtn) kioskSaveBtn.textContent = 'Save Kiosk';
          if (kioskCancelEditBtn) kioskCancelEditBtn.classList.remove('hidden');
        });
      });
    }

    function renderStaffTable() {
      if (!staffTableBody) return;
      if (staffUsersList.length === 0) {
        staffTableBody.innerHTML = '<tr><td colspan="5" style="text-align:center; color:var(--text-muted); padding:1.5rem;">No staff accounts found.</td></tr>';
        return;
      }
      staffTableBody.innerHTML = staffUsersList.map(u => {
        const assigned = (u.assigned_kiosks && u.assigned_kiosks.length > 0)
          ? u.assigned_kiosks.map(id => `<span class="badge badge-neutral" style="margin-right:0.25rem;">${escapeHTML(id)}</span>`).join('')
          : '<span style="color:var(--text-muted); font-size:0.8rem;">None</span>';
        return `
          <tr>
            <td style="font-weight:600;">${escapeHTML(u.username)}</td>
            <td><span class="badge ${u.role === 'ADMIN' ? 'badge-primary' : 'badge-neutral'}">${escapeHTML(u.role)}</span></td>
            <td><span class="badge ${u.enabled ? 'badge-success' : 'badge-danger'}">${u.enabled ? 'Enabled' : 'Disabled'}</span></td>
            <td>${assigned}</td>
            <td style="display:flex; gap:0.4rem; flex-wrap:wrap;">
              <button type="button" class="btn-secondary btn-toggle-staff" data-username="${escapeHTML(u.username)}" data-enabled="${u.enabled ? '1' : '0'}" style="font-size:0.75rem; padding:0.3rem 0.6rem;">
                ${u.enabled ? 'Disable' : 'Enable'}
              </button>
              <button type="button" class="btn-secondary btn-reset-staff-pw" data-username="${escapeHTML(u.username)}" style="font-size:0.75rem; padding:0.3rem 0.6rem;">
                Reset Password
              </button>
              <button type="button" class="btn-secondary btn-assign-kiosks" data-username="${escapeHTML(u.username)}" style="font-size:0.75rem; padding:0.3rem 0.6rem;">
                Assign Kiosks
              </button>
            </td>
          </tr>
        `;
      }).join('');

      staffTableBody.querySelectorAll('.btn-toggle-staff').forEach(btn => {
        btn.addEventListener('click', async () => {
          const uname = btn.getAttribute('data-username');
          const currentlyEnabled = btn.getAttribute('data-enabled') === '1';
          const res = await apiRequest(`/api/admin/staff/${encodeURIComponent(uname)}/status`, {
            method: 'PUT',
            body: { enabled: !currentlyEnabled }
          });
          const data = await parseResponseJSON(res);
          if (!res.ok) {
            alert(data.error || 'Failed to update status');
            return;
          }
          showToast(`Account ${!currentlyEnabled ? 'enabled' : 'disabled'}`);
          loadStaffAndKiosks();
        });
      });

      staffTableBody.querySelectorAll('.btn-reset-staff-pw').forEach(btn => {
        btn.addEventListener('click', () => {
          const uname = btn.getAttribute('data-username');
          if (staffResetUsernameInput) staffResetUsernameInput.value = uname;
          if (staffResetUsernameLabel) staffResetUsernameLabel.textContent = uname;
          if (staffResetPasswordInput) staffResetPasswordInput.value = '';
          if (staffResetModal) staffResetModal.classList.remove('hidden');
        });
      });

      staffTableBody.querySelectorAll('.btn-assign-kiosks').forEach(btn => {
        btn.addEventListener('click', () => {
          const uname = btn.getAttribute('data-username');
          const u = staffUsersList.find(item => item.username === uname);
          const currentSet = new Set((u && u.assigned_kiosks) || []);
          if (staffKiosksUsernameInput) staffKiosksUsernameInput.value = uname;
          if (staffKiosksUsernameLabel) staffKiosksUsernameLabel.textContent = uname;
          if (staffKiosksChecklist) {
            if (registeredKiosks.length === 0) {
              staffKiosksChecklist.innerHTML = '<div style="color:var(--text-muted); font-size:0.85rem;">Register at least one kiosk first.</div>';
            } else {
              staffKiosksChecklist.innerHTML = registeredKiosks.map(k => `
                <label style="display:flex; align-items:center; gap:0.5rem; padding:0.45rem 0.6rem; border:1px solid var(--border); border-radius:var(--radius-sm); cursor:pointer;">
                  <input type="checkbox" value="${escapeHTML(k.kiosk_id)}" ${currentSet.has(k.kiosk_id) ? 'checked' : ''} />
                  <span style="font-weight:600; font-family:monospace;">${escapeHTML(k.kiosk_id)}</span>
                  <span style="color:var(--text-muted); font-size:0.8rem;">— ${escapeHTML(k.display_name)}</span>
                </label>
              `).join('');
            }
          }
          if (staffKiosksModal) staffKiosksModal.classList.remove('hidden');
        });
      });
    }

    if (kioskForm) {
      kioskForm.addEventListener('submit', async (e) => {
        e.preventDefault();
        const kioskId = kioskIdInput.value.trim();
        const displayName = kioskNameInput.value.trim();
        const location = kioskLocationInput.value.trim();
        const enabled = !!kioskEnabledToggle.checked;

        let res;
        if (editingKioskId) {
          res = await apiRequest(`/api/admin/kiosks/${encodeURIComponent(editingKioskId)}`, {
            method: 'PUT',
            body: { display_name: displayName, location, enabled }
          });
        } else {
          res = await apiRequest('/api/admin/kiosks', {
            method: 'POST',
            body: { kiosk_id: kioskId, display_name: displayName, location, enabled }
          });
        }
        const data = await parseResponseJSON(res);
        if (!res.ok) {
          alert(data.error || 'Failed to save kiosk');
          return;
        }
        showToast(editingKioskId ? 'Kiosk updated' : 'Kiosk registered');
        resetKioskForm();
        loadStaffAndKiosks();
      });
    }

    if (staffCreateForm) {
      staffCreateForm.addEventListener('submit', async (e) => {
        e.preventDefault();
        const username = staffUsernameInput.value.trim();
        const password = staffPasswordInput.value;
        const role = staffRoleSelect.value;
        const res = await apiRequest('/api/admin/staff', {
          method: 'POST',
          body: { username, password, role }
        });
        const data = await parseResponseJSON(res);
        if (!res.ok) {
          alert(data.error || 'Failed to create staff account');
          return;
        }
        staffCreateForm.reset();
        showToast('Staff account created');
        loadStaffAndKiosks();
      });
    }

    if (staffResetCloseBtn) staffResetCloseBtn.addEventListener('click', () => staffResetModal.classList.add('hidden'));
    if (staffResetCancelBtn) staffResetCancelBtn.addEventListener('click', () => staffResetModal.classList.add('hidden'));
    if (staffResetForm) {
      staffResetForm.addEventListener('submit', async (e) => {
        e.preventDefault();
        const uname = staffResetUsernameInput.value;
        const newPassword = staffResetPasswordInput.value;
        const res = await apiRequest(`/api/admin/staff/${encodeURIComponent(uname)}/reset-password`, {
          method: 'POST',
          body: { new_password: newPassword }
        });
        const data = await parseResponseJSON(res);
        if (!res.ok) {
          alert(data.error || 'Failed to reset password');
          return;
        }
        staffResetModal.classList.add('hidden');
        showToast('Password reset & sessions revoked');
      });
    }

    if (staffKiosksCloseBtn) staffKiosksCloseBtn.addEventListener('click', () => staffKiosksModal.classList.add('hidden'));
    if (staffKiosksCancelBtn) staffKiosksCancelBtn.addEventListener('click', () => staffKiosksModal.classList.add('hidden'));
    if (staffKiosksForm) {
      staffKiosksForm.addEventListener('submit', async (e) => {
        e.preventDefault();
        const uname = staffKiosksUsernameInput.value;
        const checked = Array.from(staffKiosksChecklist.querySelectorAll('input[type="checkbox"]:checked')).map(el => el.value);
        const res = await apiRequest(`/api/admin/staff/${encodeURIComponent(uname)}/kiosks`, {
          method: 'PUT',
          body: { kiosk_ids: checked }
        });
        const data = await parseResponseJSON(res);
        if (!res.ok) {
          alert(data.error || 'Failed to update assignments');
          return;
        }
        staffKiosksModal.classList.add('hidden');
        showToast('Kiosk assignments updated');
        loadStaffAndKiosks();
      });
    }

    // --- Initial View Load ---
    switchNavTab('overview');
  }

  function escapeHTML(str) {
    if (!str) return '';
    return str
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;')
      .replace(/'/g, '&#039;');
  }

  // --- Exports for Testing & Window Access ---
  if (typeof module !== 'undefined' && module.exports) {
    module.exports = {
      parsePositiveInteger,
      parseRupeesToPaise,
      calculateEstimate,
      initPricingController,
      createOrdersRequestFence,
      createAdEditorState,
      executeAdArtworkUpload
    };
  }
  if (typeof window !== 'undefined') {
    window.__adminEstimator = {
      parsePositiveInteger,
      parseRupeesToPaise,
      calculateEstimate,
      initPricingController
    };
  }

  // Initial session check
  if (typeof document !== 'undefined') {
    document.addEventListener('DOMContentLoaded', checkSession);
  }

})();
