/**
 * XeroxGo Mobile Upload & Print Portal
 * Responsive Mobile UX matching reference design:
 * 1. Files Cart (Multi-file upload, document cards, delete, preview, edit settings, Place Order)
 * 2. Document Settings (Page selection, copies stepper, B&W/Color, single/double sided, orientation, 1-up/2-up)
 * 3. Print Preview (PDF.js canvas rendering, Sheet X of Y (Front/Back) pager, Flip Sheet action)
 * 4. Checkout/PIN (4 large PIN boxes, server PIN expiration, Copy PIN, order summary, live kiosk status)
 */

(function () {
  'use strict';

  // Dynamic rates fetched from /api/pricing (null until loaded)
  let rateBWSimplexPaise = null;
  let rateBWDuplexPaise = null;
  let rateColorSimplexPaise = null;
  let rateColorDuplexPaise = null;
  let kioskColorEnabled = false;
  let kioskDuplexEnabled = false;
  let pricingLoaded = false;
  const MAX_DOCUMENT_BYTES = 50_000_000;

  function validateDocumentByteSize(sizeBytes, fileName) {
    if (typeof sizeBytes === 'number' && sizeBytes > MAX_DOCUMENT_BYTES) {
      const label = fileName ? `"${fileName}"` : 'Document';
      return `${label} exceeds the 50 MB size limit.`;
    }
    return null;
  }

  const CANONICAL_UNAVAILABILITY_CODES = new Set([
    'MAINTENANCE_ACTIVE',
    'PRINTER_OFFLINE',
    'TELEMETRY_MISSING',
    'TELEMETRY_UNVERIFIED',
    'TELEMETRY_STALE',
    'EXECUTION_UNSAFE',
    'PRINTER_ERROR',
    'MALFORMED_TELEMETRY',
    'PAPER_UNKNOWN',
    'INSUFFICIENT_PAPER',
    'PRINTER_NOT_ACCEPTING'
  ]);

  function createAvailabilityController(options) {
    const opts = options || {};
    const targetKioskId = String(opts.kioskId || 'kiosk-demo').trim() || 'kiosk-demo';
    const fetchFn = opts.fetchImpl || (typeof fetch === 'function' ? fetch : null);
    const timeoutMs = (typeof opts.timeoutMs === 'number' && opts.timeoutMs > 0) ? opts.timeoutMs : 8000;
    const readyIntervalMs = (typeof opts.readyIntervalMs === 'number' && opts.readyIntervalMs > 0) ? opts.readyIntervalMs : 5000;
    const backoffIntervalsMs = Array.isArray(opts.backoffIntervalsMs) && opts.backoffIntervalsMs.length > 0
      ? opts.backoffIntervalsMs
      : [5000, 10000, 20000, 30000];
    const doc = opts.documentImpl !== undefined ? opts.documentImpl : (typeof document !== 'undefined' ? document : null);
    const onStateChange = typeof opts.onStateChange === 'function' ? opts.onStateChange : null;

    let connectivity = 'CHECKING';
    let readiness = 'UNKNOWN';
    let code = 'CHECKING';
    let portalTesting = false;
    let inFlight = false;
    let seq = 0;
    let consecutiveNonReady = 0;
    let pollTimer = null;
    let started = false;
    let destroyed = false;
    let wasHidden = Boolean(doc && doc.hidden);
    let activeAbortController = null;

    function getState() {
      if (connectivity === 'CHECKING' && readiness === 'UNKNOWN') {
        return 'CHECKING';
      }
      if (connectivity === 'REACHABLE' && readiness === 'READY') {
        return 'AVAILABLE';
      }
      return 'UNAVAILABLE';
    }

    function getSnapshot() {
      return {
        connectivity,
        readiness,
        code,
        inFlight,
        portalTesting,
        isReady: connectivity === 'REACHABLE' && readiness === 'READY'
      };
    }

    function notifyChange() {
      if (onStateChange) {
        onStateChange(getState(), getSnapshot());
      }
    }

    function clearPollTimer() {
      if (pollTimer) {
        clearTimeout(pollTimer);
        pollTimer = null;
      }
    }

    function nextDelayMs() {
      if (connectivity === 'REACHABLE' && readiness === 'READY') {
        return readyIntervalMs;
      }
      const idx = Math.max(0, Math.min(consecutiveNonReady - 1, backoffIntervalsMs.length - 1));
      return backoffIntervalsMs[idx];
    }

    function scheduleNext() {
      clearPollTimer();
      if (!started || destroyed || inFlight) {
        return;
      }
      if (doc && doc.hidden) {
        return;
      }
      const delay = nextDelayMs();
      pollTimer = setTimeout(() => {
        pollTimer = null;
        if (!started || destroyed || (doc && doc.hidden)) {
          return;
        }
        checkOnce().then(() => {
          scheduleNext();
        });
      }, delay);
    }

    function recordNonReady() {
      consecutiveNonReady = Math.min(consecutiveNonReady + 1, backoffIntervalsMs.length);
    }

    async function checkOnce() {
      if (destroyed || inFlight) {
        return getState();
      }
      if (!fetchFn) {
        portalTesting = false;
        connectivity = 'UNREACHABLE';
        readiness = 'UNKNOWN';
        code = 'UNREACHABLE';
        recordNonReady();
        notifyChange();
        return getState();
      }

      inFlight = true;
      const mySeq = ++seq;
      const controller = (typeof AbortController === 'function') ? new AbortController() : null;
      activeAbortController = controller;
      let timedOut = false;
      let shouldNotify = false;
      const timer = controller ? setTimeout(() => {
        timedOut = true;
        try { controller.abort(); } catch (_) {}
      }, timeoutMs) : null;

      try {
        const url = `/api/k/${encodeURIComponent(targetKioskId)}/availability`;
        const resp = await fetchFn(url, {
          method: 'GET',
          cache: 'no-store',
          signal: controller ? controller.signal : undefined
        });
        if (destroyed || mySeq !== seq) {
          return getState();
        }
        if (!resp || resp.status !== 200) {
          portalTesting = false;
          connectivity = 'UNREACHABLE';
          readiness = 'UNKNOWN';
          code = 'SERVICE_UNAVAILABLE';
          recordNonReady();
          shouldNotify = true;
          return getState();
        }
        const data = await resp.json();
        if (destroyed || mySeq !== seq) {
          return getState();
        }
        if (!data || typeof data !== 'object' || Array.isArray(data) || typeof data.available !== 'boolean' || typeof data.code !== 'string') {
          portalTesting = false;
          connectivity = 'REACHABLE';
          readiness = 'UNKNOWN';
          code = 'INVALID_RESPONSE';
          recordNonReady();
          shouldNotify = true;
          return getState();
        }
        const respCode = data.code.trim();
        if (data.available === true && respCode === 'READY') {
          connectivity = 'REACHABLE';
          readiness = 'READY';
          code = 'READY';
          consecutiveNonReady = 0;
        } else if (data.available === false && CANONICAL_UNAVAILABILITY_CODES.has(respCode)) {
          connectivity = 'REACHABLE';
          readiness = 'NOT_READY';
          code = respCode;
          recordNonReady();
        } else {
          connectivity = 'REACHABLE';
          readiness = 'UNKNOWN';
          code = 'INVALID_RESPONSE';
          recordNonReady();
        }
        portalTesting = data.portal_testing === true && readiness !== 'UNKNOWN';
        shouldNotify = true;
      } catch (_) {
        if (!destroyed && mySeq === seq) {
          portalTesting = false;
          connectivity = 'UNREACHABLE';
          readiness = 'UNKNOWN';
          code = timedOut ? 'TIMEOUT' : 'UNREACHABLE';
          recordNonReady();
          shouldNotify = true;
        }
      } finally {
        if (timer) clearTimeout(timer);
        if (activeAbortController === controller) {
          activeAbortController = null;
        }
        if (mySeq === seq) {
          inFlight = false;
        }
        if (shouldNotify && !destroyed && mySeq === seq) {
          notifyChange();
        }
      }
      return getState();
    }

    function handleVisibilityChange() {
      if (!started || destroyed || !doc) {
        return;
      }
      if (doc.hidden) {
        wasHidden = true;
        clearPollTimer();
        return;
      }
      if (!wasHidden) {
        return;
      }
      wasHidden = false;
      clearPollTimer();
      seq += 1;
      inFlight = false;
      if (activeAbortController) {
        try { activeAbortController.abort(); } catch (_) {}
        activeAbortController = null;
      }
      connectivity = 'CHECKING';
      readiness = 'UNKNOWN';
      code = 'CHECKING';
      notifyChange();
      checkOnce().then(() => {
        scheduleNext();
      });
    }

    function start() {
      if (destroyed) {
        return;
      }
      if (!started) {
        started = true;
        wasHidden = Boolean(doc && doc.hidden);
        if (doc && typeof doc.addEventListener === 'function') {
          doc.addEventListener('visibilitychange', handleVisibilityChange);
        }
      }
      if (!doc || !doc.hidden) {
        checkOnce().then(() => {
          scheduleNext();
        });
      }
    }

    function retryNow() {
      if (destroyed) {
        return Promise.resolve(getState());
      }
      clearPollTimer();
      if (inFlight) {
        return Promise.resolve(getState());
      }
      return checkOnce().then((state) => {
        scheduleNext();
        return state;
      });
    }

    function stop() {
      started = false;
      destroyed = true;
      seq += 1;
      inFlight = false;
      clearPollTimer();
      if (activeAbortController) {
        try { activeAbortController.abort(); } catch (_) {}
        activeAbortController = null;
      }
      if (doc && typeof doc.removeEventListener === 'function') {
        doc.removeEventListener('visibilitychange', handleVisibilityChange);
      }
    }

    return {
      getState,
      getSnapshot,
      isInFlight: () => inFlight,
      checkOnce,
      start,
      retryNow,
      stop,
      destroy: stop
    };
  }

  function pollOrderStatus({ orderId, onStatus, onUnavailable, fetchImpl = fetch, intervalMs = 2500, timeoutMs = 8000 }) {
    let stopped = false;
    let timer;
    let request;
    let failures = 0;
    async function poll() {
      const controller = new AbortController();
      request = controller;
      const deadline = setTimeout(() => controller.abort(), timeoutMs);
      try {
        const data = await Promise.race([
          (async () => {
            const response = await fetchImpl(`/api/orders/${encodeURIComponent(orderId)}/status`, { signal: controller.signal, cache: 'no-store' });
            if (!response.ok) throw new Error('Order status unavailable');
            return response.json();
          })(),
          new Promise((_, reject) => {
            if (controller.signal.aborted) reject(new Error('Order status request aborted'));
            else controller.signal.addEventListener('abort', () => reject(new Error('Order status request aborted')), { once: true });
          })
        ]);
        if (stopped) return;
        if (controller.signal.aborted || data.order_id !== orderId || !Object.hasOwn(checkoutStates, data.status)) {
          throw new Error('Order status unavailable');
        }
        failures = 0;
        onStatus(data);
        if (['COMPLETED', 'FAILED_REFUNDABLE'].includes(data.status)) stopped = true;
      } catch (_) {
        if (!stopped) {
          failures++;
          onUnavailable();
        }
      } finally {
        clearTimeout(deadline);
        request = null;
        if (!stopped) timer = setTimeout(poll, Math.min(intervalMs * 2 ** Math.min(failures, 3), 20000));
      }
    }
    void poll();
    return () => {
      stopped = true;
      clearTimeout(timer);
      request?.abort();
    };
  }

  const checkoutStates = {
    PENDING_PAYMENT: ['check', 'Your order is ready!', 'Enter this PIN at the XeroxGo kiosk to continue.'],
    PAID_WAITING: ['card', 'Payment received', 'Waiting for the printer.'],
    DISPATCHED: ['send', 'Waiting to print', 'The order has been sent to the kiosk.'],
    SPOOLING: ['files', 'Preparing to print', 'The kiosk is preparing your documents.'],
    PRINTING: ['printer', 'Printing your documents', 'Payment received.'],
    PAUSED_ERROR: ['warning', 'Printing paused', 'If your order can’t be completed, it’s eligible for a refund.'],
    FAILED_REFUNDABLE: ['warning', 'Printing stopped', 'Your order couldn’t be completed. It’s eligible for a refund.'],
    COMPLETED: ['check', 'Printing complete', 'Your documents have finished printing.'],
  };

  function checkoutState(snapshot, now, available) {
    const status = snapshot?.status;
    const unpaid = status === 'PENDING_PAYMENT';
    const expiry = unpaid && typeof snapshot.pin_expires_at === 'string' ? Date.parse(snapshot.pin_expires_at) : NaN;
    const expired = unpaid && (snapshot.pin_expired === true || expiry <= now);
    const countingDown = unpaid && !expired && Number.isFinite(expiry);
    const seconds = countingDown ? Math.ceil((expiry - now) / 1000) : 0;
    const time = [Math.floor(seconds / 60), seconds % 60].map(n => String(n).padStart(2, '0')).join(':');
    const [icon, title, message] = checkoutStates[status] || ['clock', 'Checking your order', 'Waiting for your order status.'];
    const confirmedExpired = available && unpaid && snapshot.pin_expired === true;
    const canReplace = confirmedExpired && snapshot.can_start_new_order === true;
    const checkoutInProgress = confirmedExpired && snapshot.can_start_new_order === false;
    const waitingForExpiry = unpaid && !expired && !countingDown;
    const activePrint = ['PRINTING', 'PAUSED_ERROR', 'FAILED_REFUNDABLE'].includes(status);
    const total = snapshot?.total_pages || 0;
    const printed = snapshot?.pages_printed || 0;
    const count = (activePrint || status === 'COMPLETED') && snapshot.total_documents > 0
      ? ` ${snapshot.completed_documents || 0} of ${snapshot.total_documents} documents complete.` : '';
    const progress = activePrint && total > 0 ? ` ${printed} of ${total} pages recorded.` : '';
    const reason = ['PAUSED_ERROR', 'FAILED_REFUNDABLE'].includes(status) ? snapshot.error_reason?.trim() : '';
    const paperJam = status === 'PAUSED_ERROR' && /(?:\b|_)jam(?:med)?\b/i.test(reason || '');
    const fault = reason && !paperJam ? ` Printer report: ${reason}` : '';
    return {
      icon: expired ? 'warning' : waitingForExpiry ? 'offline' : icon,
      title: expired ? 'Your PIN has expired' : waitingForExpiry ? 'Checking PIN validity' : title,
      message: expired
        ? canReplace
          ? 'This unpaid order has expired. You can start another order.'
          : checkoutInProgress
            ? 'Checkout is still in progress. You can finish paying at the kiosk.'
            : 'Checking payment status before you can start another order.'
        : waitingForExpiry ? 'PIN validity is unavailable. Checking again…'
        : paperJam ? `A paper jam interrupted printing. ${message}` : message,
      details: (progress + count + fault).trim(),
      expiryText: countingDown ? `PIN expires in ${time}` : '',
      countingDown,
      showPIN: countingDown,
      showPaymentNotice: countingDown,
      canStartNewOrder: status === 'COMPLETED' || canReplace,
      progress: status === 'COMPLETED' ? 100 : activePrint && total > 0
        ? Math.min(99, Math.max(0, Math.round(printed / total * 100))) : null,
    };
  }

  function isValidMobileAdImagePath(rawPath) {
    return typeof rawPath === 'string' && /^\/api\/ads\/images\/[0-9a-f]{32}\.(png|jpg|webp)$/.test(rawPath);
  }

  // --- Configuration from DOM ---
  let kioskID = 'kiosk-demo';
  const container = (typeof document !== 'undefined') ? (document.getElementById('app-container') || document.querySelector('.app-container')) : null;
  if (!container) {
    if (typeof module !== 'undefined' && module.exports) {
      module.exports = {
        calculateDocPrice,
        fetchPricing,
        setPricingConfig,
        formatRupees,
        getDocSelectedPages,
        createAvailabilityController,
        pollOrderStatus,
        checkoutState,
        isValidMobileAdImagePath,
        parseSafeAdLinkUrl,
        createBannerController,
        MAX_DOCUMENT_BYTES
      };
    }
    return;
  }

  kioskID = container.dataset.kioskId || 'kiosk-demo';
  const pathMatch = window.location.pathname.match(/\/k\/([^/]+)/);
  const searchParams = new URLSearchParams(window.location.search);
  const urlKiosk = (pathMatch && pathMatch[1]) || searchParams.get('kiosk_id');
  if (urlKiosk) {
    kioskID = urlKiosk;
  }
  const devMode = container.dataset.devMode === 'true' || Boolean(window.__PORTAL_TEST__);

  function setPricingConfig(tariff) {
    if (
      tariff &&
      typeof tariff.bw_simplex_price_paise === 'number' && tariff.bw_simplex_price_paise > 0 &&
      typeof tariff.bw_duplex_price_paise === 'number' && tariff.bw_duplex_price_paise > 0 &&
      typeof tariff.color_simplex_price_paise === 'number' && tariff.color_simplex_price_paise > 0 &&
      typeof tariff.color_duplex_price_paise === 'number' && tariff.color_duplex_price_paise > 0
    ) {
      rateBWSimplexPaise = tariff.bw_simplex_price_paise;
      rateBWDuplexPaise = tariff.bw_duplex_price_paise;
      rateColorSimplexPaise = tariff.color_simplex_price_paise;
      rateColorDuplexPaise = tariff.color_duplex_price_paise;
      kioskColorEnabled = Boolean(tariff.color_enabled);
      kioskDuplexEnabled = Boolean(tariff.duplex_enabled);
      pricingLoaded = true;
    } else {
      rateBWSimplexPaise = null;
      rateBWDuplexPaise = null;
      rateColorSimplexPaise = null;
      rateColorDuplexPaise = null;
      kioskColorEnabled = false;
      kioskDuplexEnabled = false;
      pricingLoaded = false;
    }

    if (typeof document !== 'undefined') {
      if (cardModeColor) {
        cardModeColor.classList.toggle('hidden', !kioskColorEnabled);
        cardModeColor.disabled = !kioskColorEnabled;
      }
      if (cardSideDouble) {
        cardSideDouble.classList.toggle('hidden', !kioskDuplexEnabled);
        cardSideDouble.disabled = !kioskDuplexEnabled;
      }
      renderCart();
    }
  }

  async function fetchPricing() {
    try {
      const resp = await fetch('/api/pricing');
      if (!resp.ok) {
        throw new Error('Failed to load pricing');
      }
      const data = await resp.json();
      setPricingConfig(data);
    } catch (err) {
      console.error('Pricing fetch failed:', err);
      setPricingConfig(null);
    }
  }

  // --- Views DOM ---
  const viewCart = document.getElementById('view-cart');
  const viewSettings = document.getElementById('view-settings');
  const viewPreview = document.getElementById('view-preview');
  const viewCheckout = document.getElementById('view-checkout');

  // View 1 (Cart) DOM
  const cartUploadCard = document.getElementById('cart-upload-card');
  const fileInput = document.getElementById('file-input');
  const uploadProcessingIndicator = document.getElementById('upload-processing-indicator');
  const uploadProcessingText = document.getElementById('upload-processing-text');
  const cartAlert = document.getElementById('cart-alert');
  const cartDocList = document.getElementById('cart-doc-list');
  const cartEmptyPlaceholder = document.getElementById('cart-empty-placeholder');
  const cartBottomBar = document.getElementById('cart-bottom-bar');
  const cartDocsCount = document.getElementById('cart-docs-count');
  const cartTotalAmount = document.getElementById('cart-total-amount');
  const btnReviewOrder = document.getElementById('btn-review-order');

  // Banner Carousel DOM
  const bannerTrack = document.getElementById('banner-track');
  const bannerDots = document.getElementById('banner-dots');
  const bannerCloseBtn = document.getElementById('banner-close-btn');
  const promoBanner = document.getElementById('promo-banner');

  // PWA DOM
  const pwaInstallBanner = document.getElementById('pwa-install-banner');
  const pwaDismissBtn = document.getElementById('pwa-dismiss-btn');
  const pwaInstallBtn = document.getElementById('pwa-install-btn');
  const pwaMiniPill = document.getElementById('pwa-mini-pill');
  const pwaPillBtn = document.getElementById('pwa-pill-btn');
  const pwaGuideModal = document.getElementById('pwa-guide-modal');
  const pwaModalCloseBtn = document.getElementById('pwa-modal-close-btn');
  const pwaModalGotItBtn = document.getElementById('pwa-modal-gotit-btn');
  let deferredPwaPrompt = null;

  // View 2 (Settings) DOM
  const btnSettingsBack = document.getElementById('btn-settings-back');
  const settingsFilename = document.getElementById('settings-filename');
  const btnSettingsMenu = document.getElementById('btn-settings-menu');
  const settingsMenuDropdown = document.getElementById('settings-menu-dropdown');
  const menuOptReset = document.getElementById('menu-opt-reset');
  const menuOptDelete = document.getElementById('menu-opt-delete');

  const btnOptAll = document.getElementById('btn-opt-all') || document.getElementById('btn-opt-all-pages');
  const btnOptRange = document.getElementById('btn-opt-range') || document.getElementById('btn-opt-custom-range');
  const btnOptSelection = document.getElementById('btn-opt-selection');
  const btnOptAllPages = btnOptAll;
  const btnOptCustomRange = btnOptRange;

  const settingsRangeBoxes = document.getElementById('settings-range-boxes');
  const inputRangeFrom = document.getElementById('input-range-from');
  const inputRangeTo = document.getElementById('input-range-to');
  const rangeErrorText = document.getElementById('range-error-text');

  const settingsSelectionControls = document.getElementById('settings-selection-controls');
  const btnSelectCheckAll = document.getElementById('btn-select-check-all');
  const btnSelectUncheckAll = document.getElementById('btn-select-uncheck-all');
  const selectionCountSummary = document.getElementById('selection-count-summary');
  const selectionErrorText = document.getElementById('selection-error-text');

  const selectionSeatsGrid = document.getElementById('selection-seats-grid');

  const settingsCustomRangeWrapper = document.getElementById('settings-custom-range-wrapper');
  const inputCustomRange = document.getElementById('input-custom-range');
  const customRangeError = document.getElementById('custom-range-error');

  const btnCopiesMinus = document.getElementById('btn-copies-minus');
  const btnCopiesPlus = document.getElementById('btn-copies-plus');
  const copiesCountDisplay = document.getElementById('copies-count-display');

  const cardModeBw = document.getElementById('card-mode-bw');
  const cardModeColor = document.getElementById('card-mode-color');
  const cardSideSingle = document.getElementById('card-side-single');
  const cardSideDouble = document.getElementById('card-side-double');
  const settingsSinglePriceLabel = document.getElementById('settings-single-price-label');
  const settingsDoublePriceLabel = document.getElementById('settings-double-price-label');

  const btnOrientAuto = document.getElementById('btn-orient-auto');
  const btnOrientPortrait = document.getElementById('btn-orient-portrait');
  const btnOrientLandscape = document.getElementById('btn-orient-landscape');

  const cardNup1 = document.getElementById('card-nup-1');
  const cardNup2 = document.getElementById('card-nup-2');
  const cardNup4 = document.getElementById('card-nup-4');
  const cardNup6 = document.getElementById('card-nup-6');

  const btnSaveDocSettings = document.getElementById('btn-save-doc-settings');
  const saveSettingsPrice = document.getElementById('save-settings-price');

  // View 3 (Preview) DOM
  const btnPreviewBack = document.getElementById('btn-preview-back');
  const previewFilename = document.getElementById('preview-filename');
  const btnPreviewMenu = document.getElementById('btn-preview-menu');
  const previewMenuDropdown = document.getElementById('preview-menu-dropdown');
  const previewMenuSettings = document.getElementById('preview-menu-settings');

  const previewLoadingSpinner = document.getElementById('preview-loading-spinner');
  const previewErrorBox = document.getElementById('preview-error-box');
  const previewErrorMsg = document.getElementById('preview-error-msg');
  const btnRetryPreview = document.getElementById('btn-retry-preview');
  const previewCanvas = document.getElementById('preview-canvas');
  const btnSheetLeft = document.getElementById('btn-sheet-left');
  const btnSheetRight = document.getElementById('btn-sheet-right');
  const previewSheetIndicator = document.getElementById('preview-sheet-indicator');
  const previewSideToggle = document.getElementById('preview-side-toggle');
  const toggleSideFront = document.getElementById('toggle-side-front');
  const toggleSideBack = document.getElementById('toggle-side-back');
  const btnSheetFlip = document.getElementById('btn-sheet-flip');

  // View 4 (Checkout) DOM
  const pinBoxes = [
    document.getElementById('pin-box-0'),
    document.getElementById('pin-box-1'),
    document.getElementById('pin-box-2'),
    document.getElementById('pin-box-3')
  ];
  const pinDigitBoxes = document.getElementById('pin-digit-boxes');
  const checkoutTitle = document.getElementById('checkout-title');
  const checkoutSubtitle = document.getElementById('checkout-subtitle');
  const checkoutIcon = document.getElementById('checkout-icon');
  const checkoutIconGlyph = document.getElementById('checkout-icon-glyph');
  const checkoutIconUse = document.getElementById('checkout-icon-use');
  const checkoutIconWarning = document.getElementById('checkout-icon-warning');
  const checkoutPaymentNotice = document.getElementById('checkout-payment-notice');
  const checkoutStatusUnavailable = document.getElementById('checkout-status-unavailable');
  const pinExpiryText = document.getElementById('pin-expiry-text');
  const btnCopyPin = document.getElementById('btn-copy-pin');
  const btnCopyPinLabel = document.getElementById('btn-copy-pin-label');
  const checkoutDocsCount = document.getElementById('checkout-docs-count');
  const checkoutTotalAmount = document.getElementById('checkout-total-amount');
  const checkoutProgress = document.getElementById('checkout-progress');
  const checkoutProgressTrack = document.getElementById('checkout-progress-track');
  const checkoutProgressBar = document.getElementById('checkout-progress-bar');
  const checkoutStatusMsg = document.getElementById('checkout-status-msg');
  const btnStartNewOrder = document.getElementById('btn-start-new-order');

  // --- Application State ---
  let cartItems = [];
  let activeSettingsDocId = null;
  let draftSettings = null;

  let activePreviewDocId = null;
  let currentPreviewSheet = 1;
  let currentPreviewSide = 'front';
  let activeRenderTask = null;
  let previewGeneration = 0;

  let activeOrderId = null;
  let isSubmittingOrder = false;
  let availabilityCtrl = null;
  let applyAvailabilityPresentationFn = null;

  function hasCustomerWork() {
    return cartItems.length > 0 || isSubmittingOrder || Boolean(activeOrderId || pendingSubmission);
  }

  function isKioskReadyForOrder() {
    return !availabilityCtrl || availabilityCtrl.getSnapshot().isReady;
  }

  function cartReadyForSubmission() {
    return cartItems.length > 0 && cartItems.every(item => item.status === 'ready');
  }

  function updateOrderButtonEligibility() {
    if (!btnReviewOrder) return;
    if (isSubmittingOrder || activeOrderId) {
      btnReviewOrder.disabled = true;
      return;
    }
    const totalCartPaise = cartItems.reduce((total, item) => total + (item.pricePaise || 0), 0);
    const canProceed = Boolean(pendingSubmission) || (pricingLoaded && cartReadyForSubmission() && totalCartPaise > 0 && isKioskReadyForOrder());
    btnReviewOrder.disabled = !canProceed;
  }
  let activeDisplayCode = '';
  let stopOrderStatusPolling = null;
  let checkoutSnapshot = null;
  let checkoutStatusAvailable = true;
  let expiryCountdownTimer = null;
  let copyLabelTimer = null;

  // --- Fast Client-Side Preview Page Helpers ---
  function getPreviewPageList(doc, settings) {
    if (!doc) return [];
    const s = settings || doc.settings;
    if (!s) return Array.from({ length: doc.totalPages }, (_, i) => i + 1);

    if (s.pageSelection === 'Custom Range') {
      const from = Math.max(1, Math.min(s.rangeFrom || 1, doc.totalPages));
      const to = Math.max(from, Math.min(s.rangeTo || doc.totalPages, doc.totalPages));
      const pages = [];
      for (let p = from; p <= to; p++) pages.push(p);
      return pages;
    } else if (s.pageSelection === 'Selection') {
      return Array.isArray(s.selectedPages)
        ? s.selectedPages.slice().sort((a, b) => a - b)
        : [];
    } else if (s.customPageRange) {
      const parsed = parseCustomPages(s.customPageRange, doc.totalPages);
      return (parsed.valid && parsed.pages.length > 0)
        ? parsed.pages
        : Array.from({ length: doc.totalPages }, (_, i) => i + 1);
    }
    return Array.from({ length: doc.totalPages }, (_, i) => i + 1);
  }

  function getPreviewTotalSheets(doc, settings) {
    if (!doc) return 1;
    const s = settings || doc.settings;
    const pages = getPreviewPageList(doc, s);
    if (pages.length === 0) return 0;
    const isDuplex = (s.sides === 'Double-sided');
    const nup = parseInt(s.pagesPerSheet, 10) || 1;
    return Math.max(1, isDuplex ? Math.ceil(pages.length / (nup * 2)) : Math.ceil(pages.length / nup));
  }

  // --- Formatting Helpers ---
  function formatRupees(paise) {
    if (typeof paise !== 'number' || isNaN(paise) || paise < 0) return '₹0.00';
    return '₹' + (paise / 100).toFixed(2);
  }

  function escapeHtml(str) {
    if (!str) return '';
    return str.replace(/[&<>'"]/g, tag => ({
      '&': '&amp;',
      '<': '&lt;',
      '>': '&gt;',
      "'": '&#39;',
      '"': '&quot;'
    }[tag] || tag));
  }

  // Parses ranges like "1-3, 5" into 1-based page numbers [1, 2, 3, 5]
  function parseCustomPages(rangeStr, maxPages) {
    if (!rangeStr || !rangeStr.trim()) {
      return { valid: false, error: 'Please enter a page range (e.g. 1-3, 5)', pages: [] };
    }
    const parts = rangeStr.split(',');
    const selected = [];
    const seen = new Set();

    for (let part of parts) {
      part = part.trim();
      if (!part) continue;

      if (part.includes('-')) {
        const segs = part.split('-');
        if (segs.length !== 2) {
          return { valid: false, error: `Invalid range format: "${part}"`, pages: [] };
        }
        const start = parseInt(segs[0].trim(), 10);
        const end = parseInt(segs[1].trim(), 10);
        if (isNaN(start) || isNaN(end) || start < 1 || start > end) {
          return { valid: false, error: `Invalid range bounds: "${part}"`, pages: [] };
        }
        if (end > maxPages) {
          return { valid: false, error: `Page ${end} exceeds total pages (${maxPages})`, pages: [] };
        }
        for (let i = start; i <= end; i++) {
          if (!seen.has(i)) {
            seen.add(i);
            selected.push(i);
          }
        }
      } else {
        const p = parseInt(part, 10);
        if (isNaN(p) || p < 1) {
          return { valid: false, error: `Invalid page number: "${part}"`, pages: [] };
        }
        if (p > maxPages) {
          return { valid: false, error: `Page ${p} exceeds total pages (${maxPages})`, pages: [] };
        }
        if (!seen.has(p)) {
          seen.add(p);
          selected.push(p);
        }
      }
    }

    if (selected.length === 0) {
      return { valid: false, error: 'No valid pages selected', pages: [] };
    }
    return { valid: true, error: null, pages: selected };
  }

  // Per-document price calculation in integer paise using fetched rates
  // Formula: floor(imposedSides/2) * duplexRate + (imposedSides%2) * simplexRate
  function calculateDocPrice(totalPages, settings) {
    if (!pricingLoaded) return 0;
    if (!settings || typeof totalPages !== 'number' || totalPages <= 0) return 0;
    let pagesCount = totalPages;
    if (settings.pageSelection === 'Custom Range') {
      const from = Math.max(1, Math.min(settings.rangeFrom || 1, totalPages));
      const to = Math.max(from, Math.min(settings.rangeTo || totalPages, totalPages));
      pagesCount = Math.max(1, to - from + 1);
    } else if (settings.pageSelection === 'Selection') {
      const sel = Array.isArray(settings.selectedPages) ? settings.selectedPages : [];
      pagesCount = sel.length;
    } else if (settings.customPageRange) {
      const parsed = parseCustomPages(settings.customPageRange, totalPages);
      if (parsed.valid && parsed.pages.length > 0) {
        pagesCount = parsed.pages.length;
      }
    }

    if (pagesCount <= 0) return 0;

    const nup = parseInt(settings.pagesPerSheet, 10) || 1;
    const imposedPages = Math.ceil(pagesCount / nup);
    const isColor = (settings.mode === 'Color') && kioskColorEnabled;
    const isDuplex = (settings.sides === 'Double-sided');
    const copies = Math.max(1, parseInt(settings.copies, 10) || 1);

    let singleCopyPricePaise = 0;
    if (isDuplex) {
      const fullSheets = Math.floor(imposedPages / 2);
      const hasOddPage = (imposedPages % 2 !== 0);
      if (isColor) {
        singleCopyPricePaise = (fullSheets * rateColorDuplexPaise) + (hasOddPage ? rateColorSimplexPaise : 0);
      } else {
        singleCopyPricePaise = (fullSheets * rateBWDuplexPaise) + (hasOddPage ? rateBWSimplexPaise : 0);
      }
    } else {
      if (isColor) {
        singleCopyPricePaise = imposedPages * rateColorSimplexPaise;
      } else {
        singleCopyPricePaise = imposedPages * rateBWSimplexPaise;
      }
    }

    return singleCopyPricePaise * copies;
  }

  function getDocSelectedPages(totalPages, settings) {
    if (!settings) return Array.from({ length: totalPages }, (_, i) => i + 1);
    if (settings.pageSelection === 'Custom Range') {
      const from = Math.max(1, Math.min(settings.rangeFrom || 1, totalPages));
      const to = Math.max(from, Math.min(settings.rangeTo || totalPages, totalPages));
      const pages = [];
      for (let p = from; p <= to; p++) pages.push(p);
      return pages;
    } else if (settings.pageSelection === 'Selection') {
      const sel = Array.isArray(settings.selectedPages) ? settings.selectedPages : [];
      return sel.slice().sort((a, b) => a - b);
    } else if (settings.customPageRange) {
      const parsed = parseCustomPages(settings.customPageRange, totalPages);
      if (parsed.valid && parsed.pages.length > 0) {
        return parsed.pages;
      }
    }
    return Array.from({ length: totalPages }, (_, i) => i + 1);
  }

  // --- View Navigation ---
  function switchView(viewName, docId) {
    if (viewName === 'settings' && pendingSubmission) return;
    previewGeneration++;
    activeRenderTask?.cancel?.();
    activeRenderTask = null;
    [viewCart, viewSettings, viewPreview, viewCheckout].forEach(v => {
      if (v) {
        v.classList.remove('active-view');
        v.classList.add('hidden');
      }
    });

    window.scrollTo({ top: 0, behavior: 'smooth' });

    if (viewName === 'cart') {
      if (viewCart) {
        viewCart.classList.remove('hidden');
        viewCart.classList.add('active-view');
      }
      renderCart();
    } else if (viewName === 'settings' || viewName === 'preview') {
      if (viewSettings) {
        viewSettings.classList.remove('hidden');
        viewSettings.classList.add('active-view');
      }
      openSettings(docId);
    } else if (viewName === 'checkout') {
      if (viewCheckout) {
        viewCheckout.classList.remove('hidden');
        viewCheckout.classList.add('active-view');
      }
    }
  }

  // --- View 1: Cart Implementation ---
  function formatFileSize(bytes) {
    if (!bytes || bytes <= 0) return '';
    if (bytes < 1024) return bytes + ' B';
    if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(1) + ' KB';
    return (bytes / (1024 * 1024)).toFixed(1) + ' MB';
  }

  function renderCart() {
    if (typeof applyAvailabilityPresentationFn === 'function') {
      applyAvailabilityPresentationFn();
    }
    if (!cartDocList) return;

    if (cartItems.length === 0) {
      cartDocList.innerHTML = '';
      if (cartEmptyPlaceholder) cartEmptyPlaceholder.classList.remove('hidden');
      if (cartBottomBar) cartBottomBar.classList.toggle('hidden', !pendingSubmission);
      if (pendingSubmission) {
        if (cartEmptyPlaceholder) cartEmptyPlaceholder.classList.add('hidden');
        if (cartDocsCount) cartDocsCount.textContent = `${pendingSubmission.count} documents`;
        if (cartTotalAmount) cartTotalAmount.textContent = '--';
        if (btnReviewOrder) btnReviewOrder.textContent = isSubmittingOrder ? 'Checking order…' : 'Check order status';
      }
      updateOrderButtonEligibility();
      return;
    }

    if (cartEmptyPlaceholder) cartEmptyPlaceholder.classList.add('hidden');
    if (cartBottomBar) cartBottomBar.classList.remove('hidden');

    let totalCartPaise = 0;
    let readyCount = 0;
    let processingCount = 0;

    cartDocList.innerHTML = '';

    cartItems.forEach((item) => {
      const card = document.createElement('div');
      card.className = 'doc-card';
      card.dataset.id = item.id;

      const isImage = item.isImage;
      const iconSvg = isImage
        ? `<svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect width="18" height="18" x="3" y="3" rx="2" ry="2"/><circle cx="9" cy="9" r="2"/><path d="m21 15-3.086-3.086a2 2 0 0 0-2.828 0L6 21"/></svg>`
        : `<svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M14.5 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7.5L14.5 2z"/><polyline points="14 2 14 8 20 8"/><line x1="16" y1="13" x2="8" y2="13"/><line x1="16" y1="17" x2="8" y2="17"/><line x1="10" y1="9" x2="8" y2="9"/></svg>`;

      if (item.status === 'processing') {
        processingCount++;
        card.innerHTML = `
          <div class="doc-card-top">
            <div class="doc-icon-box">${iconSvg}</div>
            <div class="doc-info">
              <h4 class="doc-name" title="${escapeHtml(item.name)}">${escapeHtml(item.name)}</h4>
              <div class="doc-meta">
                <span>${formatFileSize(item.size)}</span>
              </div>
              <div class="doc-status-badge badge-processing">
                <div class="spinner-icon-sm"></div>
                <span class="doc-status-text">${escapeHtml(item.statusText || 'Processing document...')}</span>
              </div>
              <div class="doc-progress-track">
                <div class="doc-progress-bar-indeterminate"></div>
              </div>
            </div>
            <div class="doc-price doc-price-calculating">--</div>
          </div>
          <div class="doc-card-bottom">
            <button type="button" class="btn-doc-delete" data-id="${item.id}">
              <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round">
                <line x1="18" y1="6" x2="6" y2="18"/>
                <line x1="6" y1="6" x2="18" y2="18"/>
              </svg>
              Cancel
            </button>
            <span class="doc-processing-hint">Preparing document...</span>
          </div>
        `;

        card.querySelector('.btn-doc-delete').addEventListener('click', (e) => {
          e.stopPropagation();
          removeDoc(item.id);
        });
      } else if (item.status === 'error') {
        card.classList.add('doc-card-error');
        card.innerHTML = `
          <div class="doc-card-top">
            <div class="doc-icon-box" style="background:#fee2e2; color:#dc2626;">
              <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="10"/><line x1="12" y1="8" x2="12" y2="12"/><line x1="12" y1="16" x2="12.01" y2="16"/></svg>
            </div>
            <div class="doc-info">
              <h4 class="doc-name" title="${escapeHtml(item.name)}">${escapeHtml(item.name)}</h4>
              <div class="doc-status-badge badge-error">
                <span>${escapeHtml(item.errorMessage || 'Failed to process file')}</span>
              </div>
            </div>
          </div>
          <div class="doc-card-bottom">
            <button type="button" class="btn-doc-delete" data-id="${item.id}">
              <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
                <path d="M3 6h18"/>
                <path d="M19 6v14c0 1-1 2-2 2H7c-1 0-2-1-2-2V6"/>
                <path d="M8 6V4c0-1 1-2 2-2h4c1 0 2 1 2 2v2"/>
                <line x1="10" y1="11" x2="10" y2="17"/>
                <line x1="14" y1="11" x2="14" y2="17"/>
              </svg>
              Remove
            </button>
            <div class="doc-actions-right">
              <button type="button" class="btn-doc-retry" data-id="${item.id}">
                <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round">
                  <path d="M21 12a9 9 0 1 1-9-9c2.52 0 4.93 1 6.74 2.74L21 8"/>
                  <path d="M21 3v5h-5"/>
                </svg>
                Retry
              </button>
            </div>
          </div>
        `;

        card.querySelector('.btn-doc-delete').addEventListener('click', (e) => {
          e.stopPropagation();
          removeDoc(item.id);
        });
        card.querySelector('.btn-doc-retry').addEventListener('click', (e) => {
          e.stopPropagation();
          retryDoc(item.id);
        });
      } else {
        // ready
        readyCount++;
        let priceDisplayHtml = '--';
        if (pricingLoaded) {
          const itemPrice = calculateDocPrice(item.totalPages, item.settings);
          item.pricePaise = itemPrice;
          totalCartPaise += itemPrice;
          priceDisplayHtml = formatRupees(itemPrice);
        } else {
          item.pricePaise = 0;
        }

        let pageCountText = `${item.totalPages} page${item.totalPages > 1 ? 's' : ''}`;
        if (item.settings.pageSelection === 'Custom Range') {
          const from = item.settings.rangeFrom || 1;
          const to = item.settings.rangeTo || item.totalPages;
          const count = Math.max(1, to - from + 1);
          pageCountText = `${count} page${count > 1 ? 's' : ''} (${from}-${to})`;
        } else if (item.settings.pageSelection === 'Selection') {
          const count = (item.settings.selectedPages || []).length;
          pageCountText = `${count} of ${item.totalPages} page${item.totalPages > 1 ? 's' : ''}`;
        }

        const sidesText = item.settings.sides === 'Double-sided' ? 'Double Side' : 'Single Side';
        let metaText = `${pageCountText} · ${item.settings.mode} · ${sidesText}`;
        const nup = parseInt(item.settings.pagesPerSheet, 10) || 1;
        if (nup > 1) {
          metaText += ` · ${nup} on 1`;
        }
        if (item.settings.orientation && item.settings.orientation !== 'Auto') {
          metaText += ` · ${item.settings.orientation}`;
        }
        if (item.settings.copies && item.settings.copies > 1) {
          metaText += ` · ${item.settings.copies} copies`;
        }
        if (item.totalSheets) {
          metaText += ` · ${item.totalSheets} sheet${item.totalSheets > 1 ? 's' : ''}`;
        }

        card.innerHTML = `
          <div class="doc-card-top">
            <div class="doc-icon-box">${iconSvg}</div>
            <div class="doc-info">
              <h4 class="doc-name" title="${escapeHtml(item.name)}">${escapeHtml(item.name)}</h4>
              <div class="doc-meta">${metaText}</div>
            </div>
          </div>
          <div class="doc-card-bottom">
            <button type="button" class="btn-doc-delete" data-id="${item.id}">
              <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
                <path d="M3 6h18"/>
                <path d="M19 6v14c0 1-1 2-2 2H7c-1 0-2-1-2-2V6"/>
                <path d="M8 6V4c0-1 1-2 2-2h4c1 0 2 1 2 2v2"/>
                <line x1="10" y1="11" x2="10" y2="17"/>
                <line x1="14" y1="11" x2="14" y2="17"/>
              </svg>
              Delete
            </button>
            <div class="doc-price">${priceDisplayHtml}</div>
            <div class="doc-actions-right">
              <button type="button" class="btn-doc-edit" data-id="${item.id}">
                <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round">
                  <line x1="4" y1="21" x2="4" y2="14"/><line x1="4" y1="10" x2="4" y2="3"/><line x1="12" y1="21" x2="12" y2="12"/><line x1="12" y1="8" x2="12" y2="3"/><line x1="20" y1="21" x2="20" y2="16"/><line x1="20" y1="12" x2="20" y2="3"/><line x1="1" y1="14" x2="7" y2="14"/><line x1="9" y1="8" x2="15" y2="8"/><line x1="17" y1="16" x2="23" y2="16"/>
                </svg>
                Edit print settings
              </button>
            </div>
          </div>
        `;

        const btnDelete = card.querySelector('.btn-doc-delete');
        if (btnDelete) {
          btnDelete.addEventListener('click', (e) => {
            e.stopPropagation();
            removeDoc(item.id);
          });
        }

        const btnEdit = card.querySelector('.btn-doc-edit');
        if (btnEdit) {
          btnEdit.addEventListener('click', (e) => {
            e.stopPropagation();
            switchView('settings', item.id);
          });
        }
      }

      cartDocList.appendChild(card);
    });

    if (cartDocsCount) {
      cartDocsCount.textContent = `${cartItems.length} document${cartItems.length > 1 ? 's' : ''}`;
    }
    const isProcessing = cartItems.some(it => it.status === 'processing');
    if (cartTotalAmount) {
      if (!pricingLoaded) {
        cartTotalAmount.textContent = '--';
      } else if (isProcessing && readyCount === 0) {
        cartTotalAmount.innerHTML = `<span class="price-loading-dots" role="status" aria-label="Calculating price"><span class="price-dot"></span><span class="price-dot"></span><span class="price-dot"></span></span>`;
      } else if (readyCount > 0 && totalCartPaise > 0) {
        cartTotalAmount.textContent = formatRupees(totalCartPaise);
      } else if (readyCount === 0 && cartItems.length > 0) {
        cartTotalAmount.textContent = '--';
      } else {
        cartTotalAmount.textContent = formatRupees(0);
      }
    }

    if (btnReviewOrder) {
      if (!isSubmittingOrder) {
        btnReviewOrder.innerHTML = `
          <span>${pendingSubmission ? 'Check order status' : 'Place Order'}</span>
          <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round"><line x1="5" y1="12" x2="19" y2="12"/><polyline points="12 5 19 12 12 19"/></svg>
        `;
      }
      updateOrderButtonEligibility();
    }
  }

  function updateCardDOM(docId) {
    const item = cartItems.find(it => it.id === docId);
    if (!item) return;
    const card = cartDocList ? cartDocList.querySelector(`.doc-card[data-id="${docId}"]`) : null;
    if (!card) return;

    const statusTextSpan = card.querySelector('.doc-status-text');
    if (statusTextSpan && item.statusText) {
      statusTextSpan.textContent = item.statusText;
    }
  }

  function removeDoc(docId) {
    if (pendingSubmission || isSubmittingOrder) return;
    const item = cartItems.find(it => it.id === docId);
    if (item && item.abortController) {
      try {
        item.abortController.abort();
      } catch (_) { }
    }
    if (item) item.pdfDoc?.destroy?.();
    cartItems = cartItems.filter(item => item.id !== docId);
    renderCart();
  }

  function retryDoc(docId) {
    const item = cartItems.find(it => it.id === docId);
    if (!item || item.status !== 'error' || pendingSubmission || isSubmittingOrder) return;
    item.status = 'processing';
    item.statusText = 'Reading document…';
    item.errorMessage = '';
    item.abortController = new AbortController();
    renderCart();
    processDocItem(item);
  }

  // --- Document Ingestion & Conversion ---
  const officeExtensions = ['.doc', '.docx', '.ppt', '.pptx', '.xls', '.xlsx', '.odt', '.ods', '.odp', '.rtf', '.txt'];
  const imageExtensions = ['.jpg', '.jpeg', '.png', '.webp', '.bmp'];

  // Only reconcile a durable submission already saved by the prior portal.
  const submissionStorageKey = 'xeroxgo-pending-submission-v1';
  let pendingSubmission = null;

  async function draftRequest(url, options = {}) {
    const response = await fetch(url, { credentials: 'same-origin', ...options });
    if (response.ok) return response;
    const body = await response.json().catch(() => ({}));
    const message = response.status === 404 || response.status === 503
      ? 'Document service is temporarily unavailable. Try again later.'
      : response.status === 410 || response.status === 401
        ? expiredDraftMessage
        : body.error || 'The document request could not be completed.';
    throw Object.assign(new Error(message), { status: response.status });
  }

  function savePendingSubmission(value) {
    pendingSubmission = value;
    try {
      if (value) sessionStorage.setItem(submissionStorageKey, JSON.stringify(value));
      else sessionStorage.removeItem(submissionStorageKey);
    } catch (_) { }
  }

  async function resolveSubmission(pending) {
    const response = await draftRequest('/api/drafts/submissions', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Idempotency-Key': pending.key },
      body: pending.payload,
    });
    let data = await response.json();
    for (let attempt = 0; data.state === 'PROCESSING' && attempt < 120; attempt++) {
      await new Promise(resolve => setTimeout(resolve, 1000));
      if (pending !== pendingSubmission) return null;
      const status = await draftRequest('/api/drafts/submissions/' + encodeURIComponent(data.submission_id));
      data = await status.json();
    }
    return pending === pendingSubmission ? data : null;
  }

  async function convertImageToPdf(selectedFile) {
    if (!window.PDFLib) {
      throw new Error('PDF processing library not loaded.');
    }
    const pdfDoc = await window.PDFLib.PDFDocument.create();
    const page = pdfDoc.addPage([595.28, 841.89]); // A4 (72 DPI)

    const nameLower = selectedFile.name.toLowerCase();
    const isJpg = nameLower.endsWith('.jpg') || nameLower.endsWith('.jpeg') || selectedFile.type === 'image/jpeg';
    const isPng = nameLower.endsWith('.png') || selectedFile.type === 'image/png';

    let embeddedImage;
    if (isJpg) {
      const bytes = await selectedFile.arrayBuffer();
      embeddedImage = await pdfDoc.embedJpg(bytes);
    } else if (isPng) {
      const bytes = await selectedFile.arrayBuffer();
      embeddedImage = await pdfDoc.embedPng(bytes);
    } else {
      const dataUrl = await new Promise((resolve, reject) => {
        const reader = new FileReader();
        reader.onload = () => resolve(reader.result);
        reader.onerror = reject;
        reader.readAsDataURL(selectedFile);
      });
      const img = new Image();
      await new Promise((resolve, reject) => {
        img.onload = resolve;
        img.onerror = reject;
        img.src = dataUrl;
      });
      const canvas = document.createElement('canvas');
      canvas.width = img.width;
      canvas.height = img.height;
      const ctx = canvas.getContext('2d');
      ctx.drawImage(img, 0, 0);
      const pngDataUrl = canvas.toDataURL('image/png');
      const pngBytes = Uint8Array.from(atob(pngDataUrl.split(',')[1]), c => c.charCodeAt(0));
      embeddedImage = await pdfDoc.embedPng(pngBytes);
    }

    const margin = 36;
    const maxWidth = 595.28 - (margin * 2);
    const maxHeight = 841.89 - (margin * 2);
    const { width, height } = embeddedImage.scaleToFit(maxWidth, maxHeight);

    page.drawImage(embeddedImage, {
      x: (595.28 - width) / 2,
      y: (841.89 - height) / 2,
      width,
      height,
    });

    return await pdfDoc.save();
  }

  async function convertDocumentOnServer(selectedFile, signal, onStatusUpdate) {
    if (selectedFile && typeof selectedFile.size === 'number' && selectedFile.size > MAX_DOCUMENT_BYTES) {
      throw new Error('File exceeds 50 MB size limit');
    }
    const formData = new FormData();
    formData.append('file', selectedFile);

    let lastStatusMsg = '';
    const reportStatus = (msg) => {
      if (onStatusUpdate && msg !== lastStatusMsg) {
        lastStatusMsg = msg;
        onStatusUpdate(msg);
      }
    };

    // 1. Initial Job Submission (POST /api/conversions)
    reportStatus('Uploading for conversion...');
    if (typeof kioskID === 'string' && kioskID && formData && typeof formData.has === 'function' && !formData.has('kiosk_id')) {
      formData.append('kiosk_id', kioskID);
    }

    let resp;
    try {
      resp = await fetch('/api/conversions', { method: 'POST', body: formData, signal });
    } catch (err) {
      if (signal && signal.aborted) throw new Error('Cancelled');
      // Do not retry POST or fall back to sync endpoint. Ambiguous network failures
      // must not trigger duplicate conversion jobs.
      throw new Error('Network error while uploading document for conversion: ' + (err.message || 'connection failed'));
    }

    if (!resp.ok) {
      let errDetail = '';
      try {
        errDetail = await resp.text();
      } catch (_) { }

      if (resp.status === 413) {
        throw new Error('File exceeds server size limit (50 MB)');
      } else if (resp.status === 400) {
        throw new Error(errDetail || 'Unsupported file format or invalid document');
      } else if (resp.status >= 500) {
        throw new Error('Conversion service error on server: ' + (errDetail || 'internal error'));
      }
      throw new Error(errDetail || `Conversion submission failed (HTTP ${resp.status})`);
    }

    let createData;
    try {
      createData = await resp.json();
    } catch (err) {
      throw new Error('Invalid JSON response received from conversion server');
    }

    const jobId = createData.job_id;
    const token = createData.token;
    if (!jobId || !token) {
      throw new Error('Conversion server response missing job_id or token');
    }

    const pollUrl = createData.poll_url || `/api/conversions/${encodeURIComponent(jobId)}?token=${encodeURIComponent(token)}`;
    let status = createData.status || 'queued';
    let downloadUrl = null;

    reportStatus('Waiting in conversion queue...');

    // 2. Status Polling Loop (GET pollUrl)
    const startTime = Date.now();
    const maxPollTimeMs = 90000; // 90 seconds
    const pollIntervalMs = 1200;
    let consecutiveNetworkErrors = 0;
    const maxConsecutiveNetworkErrors = 3;

    while (status === 'queued' || status === 'processing') {
      if (signal && signal.aborted) throw new Error('Cancelled');
      if (Date.now() - startTime > maxPollTimeMs) {
        throw new Error('Document conversion timed out after 90 seconds');
      }

      reportStatus(status === 'processing' ? 'Converting pages on server...' : 'Waiting in conversion queue...');

      await new Promise(r => setTimeout(r, pollIntervalMs));
      if (signal && signal.aborted) throw new Error('Cancelled');

      let pollResp;
      try {
        pollResp = await fetch(pollUrl, { signal });
        consecutiveNetworkErrors = 0; // reset on successful network exchange
      } catch (pollErr) {
        if (signal && signal.aborted) throw new Error('Cancelled');
        consecutiveNetworkErrors++;
        // Transient network glitch during polling: do NOT create duplicate job, retry status check
        if (consecutiveNetworkErrors <= maxConsecutiveNetworkErrors) {
          reportStatus('Connection interrupted, retrying status check...');
          continue;
        }
        throw new Error('Network error while checking conversion progress: ' + (pollErr.message || 'connection failed'));
      }

      if (pollResp.status === 404) {
        throw new Error('Conversion job expired or not found on server');
      }
      if (pollResp.status === 401 || pollResp.status === 403) {
        throw new Error('Unauthorized to query conversion job status');
      }
      if (!pollResp.ok) {
        let pollErrDetail = '';
        try { pollErrDetail = await pollResp.text(); } catch (_) { }
        throw new Error(`Failed to query conversion progress (HTTP ${pollResp.status}): ${pollErrDetail || pollResp.statusText}`);
      }

      let pollData;
      try {
        pollData = await pollResp.json();
      } catch (jsonErr) {
        throw new Error('Malformed JSON received while polling conversion progress');
      }

      status = pollData.status;
      if (status === 'completed') {
        downloadUrl = pollData.download_url;
        break;
      } else if (status === 'failed') {
        throw new Error(pollData.error_message || 'Conversion engine failed to convert document');
      } else if (status === 'expired') {
        throw new Error('Conversion job expired before completion');
      }
    }

    // 3. Artifact Download (GET downloadUrl)
    if (!downloadUrl) {
      downloadUrl = `/api/conversions/${encodeURIComponent(jobId)}/pdf?token=${encodeURIComponent(token)}`;
    }

    reportStatus('Downloading converted PDF...');

    let pdfResp;
    try {
      pdfResp = await fetch(downloadUrl, { signal });
    } catch (dlErr) {
      if (signal && signal.aborted) throw new Error('Cancelled');
      throw new Error('Network error while downloading converted PDF: ' + (dlErr.message || 'connection failed'));
    }

    if (!pdfResp.ok) {
      if (pdfResp.status === 404) {
        throw new Error('Converted PDF artifact not found or expired');
      }
      throw new Error(`Failed to download converted PDF (HTTP ${pdfResp.status})`);
    }

    return await pdfResp.arrayBuffer();
  }

  async function processDocItem(item) {
    const file = item.file;
    const controller = item.abortController;
    const signal = controller.signal;
    const current = () => !signal.aborted && item.abortController === controller && cartItems.includes(item);
    const nameLower = file.name.toLowerCase();
    const isOffice = officeExtensions.some(ext => nameLower.endsWith(ext));
    const isImage = imageExtensions.some(ext => nameLower.endsWith(ext)) || file.type.startsWith('image/');
    const isPdf = nameLower.endsWith('.pdf') || file.type === 'application/pdf';

    try {
      let pdfBytes = null;
      if (isPdf) {
        item.statusText = 'Reading PDF...';
        updateCardDOM(item.id);
        pdfBytes = await file.arrayBuffer();
      } else if (isImage) {
        item.statusText = 'Optimizing image...';
        updateCardDOM(item.id);
        pdfBytes = await convertImageToPdf(file);
      } else if (isOffice) {
        pdfBytes = await convertDocumentOnServer(file, signal, (statusMsg) => {
          if (!current()) return;
          item.statusText = statusMsg;
          updateCardDOM(item.id);
        });
      }

      if (!current()) return;

      if (!pdfBytes || pdfBytes.byteLength === 0) {
        throw new Error('Document is empty');
      }
      if (pdfBytes.byteLength > MAX_DOCUMENT_BYTES) {
        throw new Error('Prepared document exceeds the 50 MB size limit.');
      }

      item.statusText = 'Reading pages...';
      updateCardDOM(item.id);

      if (!window.pdfjsLib) {
        throw new Error('PDF viewing engine not initialized');
      }

      const loadingTask = window.pdfjsLib.getDocument({ data: pdfBytes.slice(0) });
      const cancel = () => { loadingTask.destroy?.().catch?.(() => {}); };
      signal.addEventListener('abort', cancel, { once: true });
      let pdfDoc;
      try {
        pdfDoc = await loadingTask.promise;
      } finally {
        signal.removeEventListener('abort', cancel);
      }
      if (!current()) {
        await pdfDoc.destroy?.();
        return;
      }
      const totalPages = pdfDoc.numPages;

      item.pdfBytes = pdfBytes;
      item.pdfDoc = pdfDoc;
      item.totalPages = totalPages;
      item.isImage = isImage;
      item.isOffice = isOffice;
      item.settings = {
        pageSelection: 'All',
        rangeFrom: 1,
        rangeTo: totalPages,
        selectedPages: Array.from({ length: totalPages }, (_, idx) => idx + 1),
        customPageRange: '',
        copies: 1,
        mode: 'B&W',
        sides: 'Single-sided',
        orientation: 'Auto',
        pagesPerSheet: '1'
      };
      item.selectedPages = Array.from({ length: totalPages }, (_, idx) => idx + 1);
      item.status = 'ready';
      item.statusText = '';
      item.previewPending = false;
      item.authoritativePricePaise = null;
      item.totalSheets = totalPages;
      item.pricePaise = calculateDocPrice(totalPages, item.settings);
      renderCart();
    } catch (err) {
      if (!current()) return;
      console.error('File processing error for', file.name, err);
      item.status = 'error';
      item.errorMessage = err.message || 'Processing failed';
    }

    renderCart();
  }

  async function handleFiles(files) {
    if (pendingSubmission || isSubmittingOrder || !files || files.length === 0) return;
    if (cartAlert) cartAlert.classList.add('hidden');

    const newItems = [];
    for (let i = 0; i < files.length; i++) {
      const file = files[i];
      const nameLower = file.name.toLowerCase();
      const isOffice = officeExtensions.some(ext => nameLower.endsWith(ext));
      const isImage = imageExtensions.some(ext => nameLower.endsWith(ext)) || file.type.startsWith('image/');
      const isPdf = nameLower.endsWith('.pdf') || file.type === 'application/pdf';

      if (!isPdf && !isOffice && !isImage) {
        showCartError(`Unsupported file format: ${file.name}`);
        continue;
      }

      const sizeErr = validateDocumentByteSize(file.size, file.name);
      if (sizeErr) {
        showCartError(sizeErr);
        continue;
      }

      const docId = 'doc_' + Date.now() + '_' + Math.random().toString(36).slice(2, 7) + '_' + i;
      const item = {
        id: docId,
        file: file,
        name: file.name,
        size: file.size,
        status: 'processing',
        statusText: 'Reading document…',
        errorMessage: '',
        abortController: new AbortController(),
        pdfBytes: null,
        pdfDoc: null,
        totalPages: 0,
        isImage: isImage,
        isOffice: isOffice,
        settings: {
          pageSelection: 'All',
          rangeFrom: 1,
          rangeTo: 1,
          selectedPages: [1],
          customPageRange: '',
          copies: 1,
          mode: 'B&W',
          sides: 'Single-sided',
          orientation: 'Auto',
          pagesPerSheet: '1'
        },
        selectedPages: [],
        pricePaise: 0,
        previewPending: false,
        totalSheets: 0,
        billedSides: 0,
        paddedPages: 0
      };

      cartItems.push(item);
      newItems.push(item);
    }

    // Immediately render all new cards into the DOM
    renderCart();

    // Process all newly added items concurrently
    newItems.forEach(item => {
      processDocItem(item);
    });
  }

  function showCartError(msg) {
    if (!cartAlert) return;
    cartAlert.textContent = msg;
    cartAlert.classList.remove('hidden');
    setTimeout(() => {
      cartAlert.classList.add('hidden');
    }, 6000);
  }

  // --- View 2: Document Settings & Preview Implementation ---
  function openSettings(docId) {
    if (pendingSubmission || isSubmittingOrder) return;
    activeSettingsDocId = docId;
    activePreviewDocId = docId;
    const doc = cartItems.find(d => d.id === docId);
    if (!doc) {
      switchView('cart');
      return;
    }

    draftSettings = JSON.parse(JSON.stringify(doc.settings));
    if (!draftSettings.pageSelection || draftSettings.pageSelection === 'All Pages') {
      draftSettings.pageSelection = 'All';
    }
    if (!draftSettings.rangeFrom) draftSettings.rangeFrom = 1;
    if (!draftSettings.rangeTo) draftSettings.rangeTo = doc.totalPages;
    if (!Array.isArray(draftSettings.selectedPages)) {
      draftSettings.selectedPages = Array.from({ length: doc.totalPages }, (_, idx) => idx + 1);
    }
    if (!draftSettings.pagesPerSheet) {
      draftSettings.pagesPerSheet = '1';
    }
    if (!draftSettings.orientation) {
      draftSettings.orientation = 'Auto';
    }

    if (settingsFilename) settingsFilename.textContent = doc.name;
    if (previewFilename) previewFilename.textContent = doc.name;

    currentPreviewSheet = 1;
    currentPreviewSide = 'front';

    // Dynamic rate labels on Single vs Double side based on Print Mode
    const isColor = (draftSettings.mode === 'Color') && kioskColorEnabled;
    if (settingsSinglePriceLabel) {
      settingsSinglePriceLabel.textContent = pricingLoaded ? (formatRupees(isColor ? rateColorSimplexPaise : rateBWSimplexPaise) + '/sheet') : '--';
    }
    if (settingsDoublePriceLabel) {
      settingsDoublePriceLabel.textContent = pricingLoaded ? (formatRupees(isColor ? rateColorDuplexPaise : rateBWDuplexPaise) + '/sheet') : '--';
    }

    syncSettingsUI(doc);
    renderPreviewSheet();
  }

  function syncSelectionState(doc) {
    if (!doc || !draftSettings) return;
    const selCount = Array.isArray(draftSettings.selectedPages) ? draftSettings.selectedPages.length : 0;
    if (selectionCountSummary) {
      selectionCountSummary.textContent = `${selCount} of ${doc.totalPages} pages selected`;
    }
    if (selectionErrorText) {
      selectionErrorText.classList.toggle('hidden', selCount > 0);
    }

    // Sync seat button active classes
    if (selectionSeatsGrid) {
      const seatBtns = selectionSeatsGrid.querySelectorAll('.seat-btn');
      seatBtns.forEach(btn => {
        const p = parseInt(btn.dataset.page, 10);
        const isSel = Array.isArray(draftSettings.selectedPages) && draftSettings.selectedPages.includes(p);
        btn.classList.toggle('active', isSel);
        btn.setAttribute('aria-pressed', isSel ? 'true' : 'false');
      });
    }

    const livePrice = calculateDocPrice(doc.totalPages, draftSettings);
    if (saveSettingsPrice) {
      saveSettingsPrice.textContent = pricingLoaded ? formatRupees(livePrice) : '--';
    }
  }

  function renderSelectionSeats(doc) {
    if (!selectionSeatsGrid || !doc || !draftSettings) return;
    selectionSeatsGrid.innerHTML = '';

    if (!Array.isArray(draftSettings.selectedPages)) {
      draftSettings.selectedPages = Array.from({ length: doc.totalPages }, (_, i) => i + 1);
    }

    const isDuplex = (draftSettings.sides === 'Double-sided');
    let currentViewPage = null;
    if (!isDuplex) {
      currentViewPage = currentPreviewSheet;
    } else {
      currentViewPage = (currentPreviewSide === 'front')
        ? (currentPreviewSheet - 1) * 2 + 1
        : (currentPreviewSheet - 1) * 2 + 2;
    }

    for (let p = 1; p <= doc.totalPages; p++) {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'seat-btn';
      btn.dataset.page = String(p);
      btn.textContent = String(p);
      btn.title = `Page ${p}`;

      const isSelected = draftSettings.selectedPages.includes(p);
      if (isSelected) {
        btn.classList.add('active');
        btn.setAttribute('aria-pressed', 'true');
      } else {
        btn.setAttribute('aria-pressed', 'false');
      }

      if (p === currentViewPage) {
        btn.classList.add('current-view');
      }

      btn.addEventListener('click', (e) => {
        e.stopPropagation();
        const pageNum = parseInt(btn.dataset.page, 10);
        const alreadySelected = draftSettings.selectedPages.includes(pageNum);
        if (alreadySelected) {
          draftSettings.selectedPages = draftSettings.selectedPages.filter(it => it !== pageNum);
          btn.classList.remove('active');
          btn.setAttribute('aria-pressed', 'false');
        } else {
          draftSettings.selectedPages.push(pageNum);
          draftSettings.selectedPages.sort((a, b) => a - b);
          btn.classList.add('active');
          btn.setAttribute('aria-pressed', 'true');
        }

        // Navigate preview canvas to this page if selected
        const sortedPages = draftSettings.selectedPages.slice().sort((a, b) => a - b);
        if (!alreadySelected) {
          const idx = sortedPages.indexOf(pageNum);
          if (idx !== -1) {
            if (!isDuplex) {
              currentPreviewSheet = idx + 1;
            } else {
              currentPreviewSheet = Math.floor(idx / 2) + 1;
              currentPreviewSide = (idx % 2 === 0) ? 'front' : 'back';
            }
          }
        }

        syncSelectionState(doc);
        renderPreviewSheet();
      });

      selectionSeatsGrid.appendChild(btn);
    }
  }

  function updateRangeBoxes(doc) {
    if (!doc || !draftSettings) return;
    let from = parseInt(inputRangeFrom?.value, 10);
    let to = parseInt(inputRangeTo?.value, 10);

    if (isNaN(from) || from < 1) from = 1;
    if (from > doc.totalPages) from = doc.totalPages;
    if (isNaN(to) || to < from) to = from;
    if (to > doc.totalPages) to = doc.totalPages;

    if (inputRangeFrom) inputRangeFrom.value = from;
    if (inputRangeTo) inputRangeTo.value = to;

    draftSettings.rangeFrom = from;
    draftSettings.rangeTo = to;
    draftSettings.customPageRange = (from === to) ? String(from) : `${from}-${to}`;

    if (rangeErrorText) {
      rangeErrorText.classList.add('hidden');
    }

    const livePrice = calculateDocPrice(doc.totalPages, draftSettings);
    if (saveSettingsPrice) {
      saveSettingsPrice.textContent = pricingLoaded ? formatRupees(livePrice) : '--';
    }
  }

  function syncSettingsUI(doc) {
    // 1. Page Selection (3 Options: All, Custom Range, Selection)
    const isAll = (!draftSettings.pageSelection || draftSettings.pageSelection === 'All' || draftSettings.pageSelection === 'All Pages');
    const isRange = (draftSettings.pageSelection === 'Custom Range');
    const isSelection = (draftSettings.pageSelection === 'Selection');

    if (btnOptAll) btnOptAll.classList.toggle('active', isAll);
    if (btnOptRange) btnOptRange.classList.toggle('active', isRange);
    if (btnOptSelection) btnOptSelection.classList.toggle('active', isSelection);

    if (settingsRangeBoxes) {
      settingsRangeBoxes.classList.toggle('hidden', !isRange);
      if (isRange) {
        if (!draftSettings.rangeFrom) draftSettings.rangeFrom = 1;
        if (!draftSettings.rangeTo) draftSettings.rangeTo = doc.totalPages;
        if (inputRangeFrom) {
          inputRangeFrom.max = doc.totalPages;
          inputRangeFrom.value = draftSettings.rangeFrom;
        }
        if (inputRangeTo) {
          inputRangeTo.max = doc.totalPages;
          inputRangeTo.value = draftSettings.rangeTo;
        }
      }
    }

    if (settingsSelectionControls) {
      settingsSelectionControls.classList.toggle('hidden', !isSelection);
      if (isSelection) {
        if (!Array.isArray(draftSettings.selectedPages)) {
          draftSettings.selectedPages = Array.from({ length: doc.totalPages }, (_, i) => i + 1);
        }
        renderSelectionSeats(doc);
        syncSelectionState(doc);
      }
    }

    // 2. Copies
    if (copiesCountDisplay) copiesCountDisplay.textContent = draftSettings.copies;

    // 3. Print Mode
    if (!kioskColorEnabled && draftSettings.mode === 'Color') {
      draftSettings.mode = 'B&W';
    }
    cardModeBw.classList.toggle('active', draftSettings.mode === 'B&W');
    cardModeColor.classList.toggle('active', draftSettings.mode === 'Color');

    // 4. Print Sides
    if (!kioskDuplexEnabled && draftSettings.sides === 'Double-sided') {
      draftSettings.sides = 'Single-sided';
    }
    cardSideSingle.classList.toggle('active', draftSettings.sides === 'Single-sided');
    cardSideDouble.classList.toggle('active', draftSettings.sides === 'Double-sided');

    // Dynamic rate labels on Single vs Double side based on Print Mode
    const isColorChoice = (draftSettings.mode === 'Color') && kioskColorEnabled;
    if (settingsSinglePriceLabel) {
      settingsSinglePriceLabel.textContent = pricingLoaded ? (formatRupees(isColorChoice ? rateColorSimplexPaise : rateBWSimplexPaise) + '/sheet') : '--';
    }
    if (settingsDoublePriceLabel) {
      settingsDoublePriceLabel.textContent = pricingLoaded ? (formatRupees(isColorChoice ? rateColorDuplexPaise : rateBWDuplexPaise) + '/sheet') : '--';
    }

    // 5. Orientation
    btnOrientAuto.classList.toggle('active', draftSettings.orientation === 'Auto');
    btnOrientPortrait.classList.toggle('active', draftSettings.orientation === 'Portrait');
    btnOrientLandscape.classList.toggle('active', draftSettings.orientation === 'Landscape');

    // 6. Pages per sheet
    const curNup = String(draftSettings.pagesPerSheet || '1');
    if (cardNup1) cardNup1.classList.toggle('active', curNup === '1');
    if (cardNup2) cardNup2.classList.toggle('active', curNup === '2');
    if (cardNup4) cardNup4.classList.toggle('active', curNup === '4');
    if (cardNup6) cardNup6.classList.toggle('active', curNup === '6');

    // Live bottom price button
    const livePrice = calculateDocPrice(doc.totalPages, draftSettings);
    if (saveSettingsPrice) saveSettingsPrice.textContent = pricingLoaded ? formatRupees(livePrice) : '--';

    if (previewSideToggle) {
      previewSideToggle.classList.toggle('hidden', draftSettings.sides !== 'Double-sided');
    }
    if (btnSheetFlip) {
      btnSheetFlip.classList.toggle('hidden', draftSettings.sides !== 'Double-sided');
    }
  }

  function setupSettingsEventListeners() {
    btnSettingsBack.addEventListener('click', () => switchView('cart'));

    // Dropdown menu
    btnSettingsMenu.addEventListener('click', (e) => {
      e.stopPropagation();
      settingsMenuDropdown.classList.toggle('hidden');
    });
    document.addEventListener('click', () => {
      if (settingsMenuDropdown) settingsMenuDropdown.classList.add('hidden');
    });

    menuOptReset.addEventListener('click', () => {
      const doc = cartItems.find(d => d.id === activeSettingsDocId);
      if (!doc) return;
      draftSettings = {
        pageSelection: 'All',
        rangeFrom: 1,
        rangeTo: doc.totalPages,
        selectedPages: Array.from({ length: doc.totalPages }, (_, idx) => idx + 1),
        customPageRange: '',
        copies: 1,
        mode: 'B&W',
        sides: 'Single-sided',
        orientation: 'Auto',
        pagesPerSheet: '1'
      };
      currentPreviewSheet = 1;
      currentPreviewSide = 'front';
      syncSettingsUI(doc);
      renderPreviewSheet();
    });

    menuOptDelete.addEventListener('click', () => {
      if (activeSettingsDocId) {
        removeDoc(activeSettingsDocId);
        switchView('cart');
      }
    });

    // 3-Way Page Selection buttons
    if (btnOptAll) {
      btnOptAll.addEventListener('click', () => {
        draftSettings.pageSelection = 'All';
        draftSettings.customPageRange = '';
        currentPreviewSheet = 1;
        const doc = cartItems.find(d => d.id === activeSettingsDocId);
        if (doc) {
          syncSettingsUI(doc);
          renderPreviewSheet();
        }
      });
    }

    if (btnOptRange) {
      btnOptRange.addEventListener('click', () => {
        draftSettings.pageSelection = 'Custom Range';
        const doc = cartItems.find(d => d.id === activeSettingsDocId);
        if (doc) {
          if (!draftSettings.rangeFrom) draftSettings.rangeFrom = 1;
          if (!draftSettings.rangeTo) draftSettings.rangeTo = doc.totalPages;
          currentPreviewSheet = 1;
          syncSettingsUI(doc);
          if (inputRangeFrom) inputRangeFrom.focus();
          renderPreviewSheet();
        }
      });
    }

    if (btnOptSelection) {
      btnOptSelection.addEventListener('click', () => {
        draftSettings.pageSelection = 'Selection';
        const doc = cartItems.find(d => d.id === activeSettingsDocId);
        if (doc) {
          if (!Array.isArray(draftSettings.selectedPages) || draftSettings.selectedPages.length === 0) {
            draftSettings.selectedPages = Array.from({ length: doc.totalPages }, (_, i) => i + 1);
          }
          currentPreviewSheet = 1;
          syncSettingsUI(doc);
          renderPreviewSheet();
        }
      });
    }

    // Direct Range Numeric Input Boxes (From & To)
    if (inputRangeFrom) {
      inputRangeFrom.addEventListener('input', () => {
        const doc = cartItems.find(d => d.id === activeSettingsDocId);
        if (!doc) return;
        let from = parseInt(inputRangeFrom.value, 10);
        if (isNaN(from)) return;
        if (from < 1) from = 1;
        if (from > doc.totalPages) from = doc.totalPages;

        let to = parseInt(inputRangeTo?.value, 10);
        if (isNaN(to) || to < from) {
          to = from;
          if (inputRangeTo) inputRangeTo.value = to;
        }
        draftSettings.rangeFrom = from;
        draftSettings.rangeTo = to;
        draftSettings.customPageRange = (from === to) ? String(from) : `${from}-${to}`;

        const livePrice = calculateDocPrice(doc.totalPages, draftSettings);
        if (saveSettingsPrice) saveSettingsPrice.textContent = pricingLoaded ? formatRupees(livePrice) : '--';
        renderPreviewSheet();
      });

      inputRangeFrom.addEventListener('change', () => {
        const doc = cartItems.find(d => d.id === activeSettingsDocId);
        if (doc) {
          updateRangeBoxes(doc);
          currentPreviewSheet = 1;
          renderPreviewSheet();
        }
      });
    }

    if (inputRangeTo) {
      inputRangeTo.addEventListener('input', () => {
        const doc = cartItems.find(d => d.id === activeSettingsDocId);
        if (!doc) return;
        let to = parseInt(inputRangeTo.value, 10);
        if (isNaN(to)) return;
        if (to > doc.totalPages) to = doc.totalPages;

        let from = parseInt(inputRangeFrom?.value, 10);
        if (isNaN(from) || from > to) {
          from = Math.max(1, to);
          if (inputRangeFrom) inputRangeFrom.value = from;
        }
        draftSettings.rangeFrom = from;
        draftSettings.rangeTo = to;
        draftSettings.customPageRange = (from === to) ? String(from) : `${from}-${to}`;

        const livePrice = calculateDocPrice(doc.totalPages, draftSettings);
        if (saveSettingsPrice) saveSettingsPrice.textContent = pricingLoaded ? formatRupees(livePrice) : '--';
        renderPreviewSheet();
      });

      inputRangeTo.addEventListener('change', () => {
        const doc = cartItems.find(d => d.id === activeSettingsDocId);
        if (doc) {
          updateRangeBoxes(doc);
          currentPreviewSheet = 1;
          renderPreviewSheet();
        }
      });
    }

    // Selection Controls (Check All / Uncheck All)
    if (btnSelectCheckAll) {
      btnSelectCheckAll.addEventListener('click', () => {
        const doc = cartItems.find(d => d.id === activeSettingsDocId);
        if (!doc || !draftSettings) return;
        draftSettings.selectedPages = Array.from({ length: doc.totalPages }, (_, i) => i + 1);
        currentPreviewSheet = 1;
        syncSelectionState(doc);
        renderPreviewSheet();
      });
    }

    if (btnSelectUncheckAll) {
      btnSelectUncheckAll.addEventListener('click', () => {
        const doc = cartItems.find(d => d.id === activeSettingsDocId);
        if (!doc || !draftSettings) return;
        draftSettings.selectedPages = [];
        currentPreviewSheet = 1;
        syncSelectionState(doc);
        renderPreviewSheet();
      });
    }

    // Copies Stepper
    btnCopiesMinus.addEventListener('click', () => {
      if (draftSettings.copies > 1) {
        draftSettings.copies--;
        const doc = cartItems.find(d => d.id === activeSettingsDocId);
        if (doc) {
          syncSettingsUI(doc);
          renderPreviewSheet();
        }
      }
    });

    btnCopiesPlus.addEventListener('click', () => {
      if (draftSettings.copies < 99) {
        draftSettings.copies++;
        const doc = cartItems.find(d => d.id === activeSettingsDocId);
        if (doc) {
          syncSettingsUI(doc);
          renderPreviewSheet();
        }
      }
    });

    // Print Mode Cards (Instant update)
    cardModeBw.addEventListener('click', () => {
      draftSettings.mode = 'B&W';
      const doc = cartItems.find(d => d.id === activeSettingsDocId);
      if (doc) {
        syncSettingsUI(doc);
        renderPreviewSheet();
      }
    });

    cardModeColor.addEventListener('click', () => {
      if (!kioskColorEnabled) return;
      draftSettings.mode = 'Color';
      const doc = cartItems.find(d => d.id === activeSettingsDocId);
      if (doc) {
        syncSettingsUI(doc);
        renderPreviewSheet();
      }
    });

    // Print Sides Cards (Instant duplex update)
    cardSideSingle.addEventListener('click', () => {
      draftSettings.sides = 'Single-sided';
      const doc = cartItems.find(d => d.id === activeSettingsDocId);
      if (doc) {
        currentPreviewSide = 'front';
        currentPreviewSheet = 1;
        syncSettingsUI(doc);
        renderPreviewSheet();
      }
    });

    cardSideDouble.addEventListener('click', () => {
      if (!kioskDuplexEnabled) return;
      draftSettings.sides = 'Double-sided';
      const doc = cartItems.find(d => d.id === activeSettingsDocId);
      if (doc) {
        syncSettingsUI(doc);
        renderPreviewSheet();
      }
    });

    // Orientation Controls
    btnOrientAuto.addEventListener('click', () => {
      draftSettings.orientation = 'Auto';
      const doc = cartItems.find(d => d.id === activeSettingsDocId);
      if (doc) {
        syncSettingsUI(doc);
        renderPreviewSheet();
      }
    });

    btnOrientPortrait.addEventListener('click', () => {
      draftSettings.orientation = 'Portrait';
      const doc = cartItems.find(d => d.id === activeSettingsDocId);
      if (doc) {
        syncSettingsUI(doc);
        renderPreviewSheet();
      }
    });

    btnOrientLandscape.addEventListener('click', () => {
      draftSettings.orientation = 'Landscape';
      const doc = cartItems.find(d => d.id === activeSettingsDocId);
      if (doc) {
        syncSettingsUI(doc);
        renderPreviewSheet();
      }
    });

    // Pages Per Sheet Controls (1, 2, 4, 6)
    const handleNupChange = (nupVal) => {
      draftSettings.pagesPerSheet = nupVal;
      const doc = cartItems.find(d => d.id === activeSettingsDocId);
      if (doc) {
        currentPreviewSheet = 1;
        syncSettingsUI(doc);
        renderPreviewSheet();
      }
    };

    if (cardNup1) cardNup1.addEventListener('click', () => handleNupChange('1'));
    if (cardNup2) cardNup2.addEventListener('click', () => handleNupChange('2'));
    if (cardNup4) cardNup4.addEventListener('click', () => handleNupChange('4'));
    if (cardNup6) cardNup6.addEventListener('click', () => handleNupChange('6'));

    // Retry Preview Button
    if (btnRetryPreview) {
      btnRetryPreview.addEventListener('click', () => {
        const doc = cartItems.find(d => d.id === (activeSettingsDocId || activePreviewDocId));
        if (doc) {
          renderPreviewSheet();
        }
      });
    }

    // Save Settings Button
    btnSaveDocSettings.addEventListener('click', () => {
      const doc = cartItems.find(d => d.id === activeSettingsDocId);
      if (!doc) return;

      if (draftSettings.pageSelection === 'Selection') {
        const selCount = Array.isArray(draftSettings.selectedPages) ? draftSettings.selectedPages.length : 0;
        if (selCount === 0) {
          if (selectionErrorText) selectionErrorText.classList.remove('hidden');
          return;
        }
      }

      if (draftSettings.pageSelection === 'Custom Range') {
        updateRangeBoxes(doc);
      } else if (draftSettings.customPageRange) {
        const parsed = parseCustomPages(draftSettings.customPageRange, doc.totalPages);
        if (!parsed.valid) {
          if (customRangeError) {
            customRangeError.textContent = parsed.error;
            customRangeError.classList.remove('hidden');
          }
          return;
        }
      }

      doc.settings = JSON.parse(JSON.stringify(draftSettings));
      doc.selectedPages = getDocSelectedPages(doc.totalPages, doc.settings);

      const isDuplex = (doc.settings.sides === 'Double-sided');
      const nup = parseInt(doc.settings.pagesPerSheet, 10) || 1;
      const count = doc.selectedPages.length;
      doc.totalSheets = Math.max(1, isDuplex ? Math.ceil(count / (nup * 2)) : Math.ceil(count / nup));
      doc.pricePaise = calculateDocPrice(doc.totalPages, doc.settings);

      switchView('cart');
    });
  }

  // --- View 3: Print Preview Engine (Unified inside View 2) ---
  function openPreview(docId) {
    // Kept for backward compatibility: redirects directly to unified settings
    openSettings(docId);
  }

  async function renderPreviewSheet() {
    const generation = ++previewGeneration;
    activeRenderTask?.cancel?.();
    activeRenderTask = null;
    const doc = cartItems.find(d => d.id === (activeSettingsDocId || activePreviewDocId));
    if (!doc || !doc.pdfDoc) return;

    const isDuplex = draftSettings ? (draftSettings.sides === 'Double-sided') : (doc.settings.sides === 'Double-sided');
    const nup = draftSettings ? (parseInt(draftSettings.pagesPerSheet, 10) || 1) : 1;

    // Resolve pages browsable in preview
    const pages = getPreviewPageList(doc, draftSettings);

    if (pages.length === 0) {
      if (btnSheetLeft) btnSheetLeft.disabled = true;
      if (btnSheetRight) btnSheetRight.disabled = true;
      if (previewSideToggle) previewSideToggle.classList.add('hidden');
      if (previewSheetIndicator) previewSheetIndicator.textContent = '0 of 0 sheets';

      if (selectionSeatsGrid) {
        const seatBtns = selectionSeatsGrid.querySelectorAll('.seat-btn');
        seatBtns.forEach(btn => btn.classList.remove('current-view'));
      }

      const canvas = previewCanvas;
      if (canvas) {
        canvas.width = 160;
        canvas.height = 226;
        canvas.style.width = '160px';
        canvas.style.height = '226px';
        const ctx = canvas.getContext('2d');
        ctx.fillStyle = '#ffffff';
        ctx.fillRect(0, 0, canvas.width, canvas.height);
        ctx.strokeStyle = '#e2e8f0';
        ctx.strokeRect(1, 1, canvas.width - 2, canvas.height - 2);

        ctx.fillStyle = '#94a3b8';
        ctx.font = '600 13px system-ui, sans-serif';
        ctx.textAlign = 'center';
        ctx.fillText('No Pages Selected', canvas.width / 2, canvas.height / 2 - 8);
        ctx.font = '11px system-ui, sans-serif';
        ctx.fillText('Select pages below', canvas.width / 2, canvas.height / 2 + 10);
      }
      if (previewLoadingSpinner) previewLoadingSpinner.classList.add('hidden');
      return;
    }

    const totalSheets = Math.max(1, isDuplex ? Math.ceil(pages.length / (nup * 2)) : Math.ceil(pages.length / nup));

    // Bounds check
    if (currentPreviewSheet < 1) currentPreviewSheet = 1;
    if (currentPreviewSheet > totalSheets) currentPreviewSheet = totalSheets;

    // Pager indicators
    if (btnSheetLeft) btnSheetLeft.disabled = (currentPreviewSheet <= 1);
    if (btnSheetRight) btnSheetRight.disabled = (currentPreviewSheet >= totalSheets);

    if (previewSideToggle) {
      previewSideToggle.classList.toggle('hidden', !isDuplex);
    }
    if (toggleSideFront && toggleSideBack) {
      toggleSideFront.classList.toggle('active', currentPreviewSide === 'front');
      toggleSideFront.setAttribute('aria-pressed', currentPreviewSide === 'front');
      toggleSideBack.classList.toggle('active', currentPreviewSide === 'back');
      toggleSideBack.setAttribute('aria-pressed', currentPreviewSide === 'back');
    }
    if (btnSheetFlip) {
      btnSheetFlip.classList.toggle('hidden', !isDuplex);
    }

    if (previewSheetIndicator) {
      previewSheetIndicator.textContent = `Sheet ${currentPreviewSheet} of ${totalSheets}`;
    }

    // Determine 1-based PDF page index
    let pageNumToRender = null;
    if (!isDuplex) {
      pageNumToRender = pages[(currentPreviewSheet - 1) * nup] || null;
    } else {
      if (currentPreviewSide === 'front') {
        pageNumToRender = pages[(currentPreviewSheet - 1) * (nup * 2)] || null;
      } else {
        const backIdx = (currentPreviewSheet - 1) * (nup * 2) + nup;
        pageNumToRender = (backIdx < pages.length) ? pages[backIdx] : null;
      }
    }

    // Synchronize active seat focus ring with currently displayed page
    if (selectionSeatsGrid && pageNumToRender !== null) {
      const seatBtns = selectionSeatsGrid.querySelectorAll('.seat-btn');
      seatBtns.forEach(btn => {
        const p = parseInt(btn.dataset.page, 10);
        btn.classList.toggle('current-view', p === pageNumToRender);
      });
    }

    if (previewCanvas) {
      previewCanvas.classList.remove('page-excluded');
    }

    if (previewLoadingSpinner) previewLoadingSpinner.classList.add('hidden');
    if (previewErrorBox) previewErrorBox.classList.add('hidden');

    try {
      const canvas = previewCanvas;
      if (!canvas) return;
      const ctx = canvas.getContext('2d');

      if (pageNumToRender === null) {
        // Blank back sheet for odd duplex
        canvas.width = 160;
        canvas.height = 226;
        canvas.style.width = '160px';
        canvas.style.height = '226px';
        ctx.fillStyle = '#ffffff';
        ctx.fillRect(0, 0, canvas.width, canvas.height);
        ctx.strokeStyle = '#e2e8f0';
        ctx.strokeRect(1, 1, canvas.width - 2, canvas.height - 2);

        ctx.fillStyle = '#94a3b8';
        ctx.font = '600 13px system-ui, sans-serif';
        ctx.textAlign = 'center';
        ctx.fillText('Blank Page', canvas.width / 2, canvas.height / 2 - 8);
        ctx.font = '11px system-ui, sans-serif';
        ctx.fillText('(Duplex back sheet)', canvas.width / 2, canvas.height / 2 + 10);
        if (previewLoadingSpinner) previewLoadingSpinner.classList.add('hidden');
        return;
      }

      const page = await doc.pdfDoc.getPage(pageNumToRender);
      if (generation !== previewGeneration) return;

      // Determine orientation rotation
      let renderRotation = page.rotate || 0;
      if (draftSettings) {
        if (draftSettings.orientation === 'Landscape' && page.view[2] < page.view[3]) {
          renderRotation = (renderRotation + 90) % 360;
        } else if (draftSettings.orientation === 'Portrait' && page.view[2] > page.view[3]) {
          renderRotation = (renderRotation + 90) % 360;
        }
      }

      const rawViewport = page.getViewport({ scale: 1.0, rotation: renderRotation });

      // Fit preview to the available stage dimensions while keeping aspect ratio
      const stageEl = canvas.parentElement;
      const stageStyle = stageEl ? window.getComputedStyle(stageEl) : null;
      const padX = stageStyle
        ? (parseFloat(stageStyle.paddingLeft) || 0) + (parseFloat(stageStyle.paddingRight) || 0)
        : 16;
      const availableW = (stageEl && stageEl.clientWidth > 0)
        ? (stageEl.clientWidth - padX)
        : Math.min(window.innerWidth - 64, 536);
      const maxStageW = Math.max(220, availableW);
      const maxStageH = (window.innerWidth >= 600)
        ? Math.min(420, Math.max(320, Math.round(window.innerHeight * 0.48)))
        : Math.min(360, Math.max(280, Math.round(window.innerHeight * 0.45)));
      const scale = Math.min(maxStageW / rawViewport.width, maxStageH / rawViewport.height, 3.0);
      const scaledViewport = page.getViewport({ scale: scale, rotation: renderRotation });

      // Crisp rendering support
      const dpr = window.devicePixelRatio || 1;
      canvas.width = Math.round(scaledViewport.width * dpr);
      canvas.height = Math.round(scaledViewport.height * dpr);
      canvas.style.width = `${Math.round(scaledViewport.width)}px`;
      canvas.style.height = 'auto';

      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);

      const renderContext = {
        canvasContext: ctx,
        viewport: scaledViewport
      };

      activeRenderTask = page.render(renderContext);
      await activeRenderTask.promise;
      if (generation !== previewGeneration) return;
      activeRenderTask = null;

      // Apply grayscale filter if B&W
      const currentMode = draftSettings ? draftSettings.mode : doc.settings.mode;
      if (currentMode === 'B&W') {
        canvas.style.filter = 'grayscale(100%) contrast(105%)';
      } else {
        canvas.style.filter = 'none';
      }

      // Update canvas title tooltip
      if (isDuplex) {
        canvas.title = `Double-sided (${currentPreviewSide === 'front' ? 'Front' : 'Back'}) - Tap sheet to flip`;
      } else {
        canvas.title = 'Single-sided sheet';
      }
    } catch (renderErr) {
      if (generation === previewGeneration && renderErr.name !== 'RenderingCancelledException') {
        console.error('Preview render error:', renderErr);
        if (previewErrorBox) previewErrorBox.classList.remove('hidden');
      }
    } finally {
      if (generation === previewGeneration && previewLoadingSpinner) previewLoadingSpinner.classList.add('hidden');
    }
  }

  function setupPreviewEventListeners() {
    if (btnPreviewBack) btnPreviewBack.addEventListener('click', () => switchView('cart'));

    if (btnSheetLeft) {
      btnSheetLeft.addEventListener('click', () => {
        if (currentPreviewSheet > 1) {
          currentPreviewSheet--;
          renderPreviewSheet();
        }
      });
    }

    if (btnSheetRight) {
      btnSheetRight.addEventListener('click', () => {
        const doc = cartItems.find(d => d.id === (activeSettingsDocId || activePreviewDocId));
        if (!doc) return;
        const totalSheets = getPreviewTotalSheets(doc, draftSettings);
        if (currentPreviewSheet < totalSheets) {
          currentPreviewSheet++;
          renderPreviewSheet();
        }
      });
    }

    const setPreviewSide = (targetSide, triggerAnim = true) => {
      const doc = cartItems.find(d => d.id === (activeSettingsDocId || activePreviewDocId));
      if (!doc) return;
      const isDuplex = (draftSettings ? draftSettings.sides : doc.settings.sides) === 'Double-sided';
      if (!isDuplex) return;
      if (currentPreviewSide === targetSide) return;
      currentPreviewSide = targetSide;
      if (triggerAnim && previewCanvas) {
        previewCanvas.classList.remove('flipping');
        void previewCanvas.offsetWidth; // trigger reflow
        previewCanvas.classList.add('flipping');
        setTimeout(() => previewCanvas.classList.remove('flipping'), 300);
      }
      renderPreviewSheet();
    };

    if (toggleSideFront) {
      toggleSideFront.addEventListener('click', () => setPreviewSide('front', false));
    }
    if (toggleSideBack) {
      toggleSideBack.addEventListener('click', () => setPreviewSide('back', false));
    }

    const triggerFlip = () => {
      const doc = cartItems.find(d => d.id === (activeSettingsDocId || activePreviewDocId));
      if (!doc) return;
      const isDuplex = (draftSettings ? draftSettings.sides : doc.settings.sides) === 'Double-sided';
      if (isDuplex) {
        setPreviewSide(currentPreviewSide === 'front' ? 'back' : 'front', true);
      } else {
        // Simplex - advance to next sheet if available
        if (btnSheetRight && !btnSheetRight.disabled) {
          btnSheetRight.click();
        }
      }
    };

    if (btnSheetFlip) {
      btnSheetFlip.addEventListener('click', triggerFlip);
    }

    // Direct flip gesture when tapping or clicking on the canvas
    if (previewCanvas) {
      previewCanvas.addEventListener('click', triggerFlip);
    }

    // Re-fit preview when viewport resizes
    let previewResizeTimer = null;
    window.addEventListener('resize', () => {
      clearTimeout(previewResizeTimer);
      previewResizeTimer = setTimeout(() => {
        if (viewSettings && !viewSettings.classList.contains('hidden')) {
          renderPreviewSheet();
        }
      }, 150);
    });

    if (btnPreviewMenu) {
      btnPreviewMenu.addEventListener('click', (e) => {
        e.stopPropagation();
        if (previewMenuDropdown) previewMenuDropdown.classList.toggle('hidden');
      });
    }

    if (previewMenuSettings) {
      previewMenuSettings.addEventListener('click', () => {
        if (activePreviewDocId) {
          switchView('settings', activePreviewDocId);
        }
      });
    }
  }

  // --- View 4: Checkout & Order Submission Implementation ---
  async function submitOrder() {
    if (isSubmittingOrder || activeOrderId) return;
    if (!pendingSubmission && !pricingLoaded) {
      showCartError('Pricing is currently unavailable. Please refresh or try again later.');
      return;
    }
    if (!pendingSubmission && !isKioskReadyForOrder()) {
      showCartError('Kiosk is not ready to accept orders right now. Your documents remain in this page — please try again once the kiosk is ready.');
      updateOrderButtonEligibility();
      return;
    }
    if (!pendingSubmission && !cartReadyForSubmission()) {
      showCartError(cartItems.length
        ? 'Wait for every document to finish, or retry or remove any failed documents.'
        : 'Please add at least one document to proceed.');
      return;
    }
    if (!pendingSubmission && btnReviewOrder?.disabled) return;

    isSubmittingOrder = true;
    btnReviewOrder.disabled = true;
    btnReviewOrder.innerHTML = `<span>Generating PIN...</span>`;

    try {
      let data;
      let documentCount;
      if (pendingSubmission) {
        // Never convert an unresolved durable submission into a new multipart order.
        const pending = pendingSubmission;
        data = await resolveSubmission(pending);
        if (!data) return;
        if (data.state === 'FAILED') {
          savePendingSubmission(null);
          throw Object.assign(new Error(data.error || 'The order could not be accepted. Check your options and retry.'), { code: data.code || '' });
        }
        if (data.state !== 'ACCEPTED') throw new Error('The order is still processing. Retry to check its status.');
        documentCount = pending.count;
      } else {
        const formData = new FormData();
        const metadata = [];
        let totalOrderPayloadBytes = 0;
        for (const item of cartItems) {
          let filePayload = item.file;
          if (item.isImage || item.isOffice) {
            if (!item.pdfBytes?.byteLength) throw new Error('Prepared document is missing. Remove it and add it again.');
            filePayload = new File([item.pdfBytes], item.name.replace(/\.[^.]+$/, '') + '.pdf', { type: 'application/pdf' });
          }
          if (filePayload.size > MAX_DOCUMENT_BYTES) throw new Error('"' + item.name + '" exceeds the 50 MB size limit.');
          totalOrderPayloadBytes += filePayload.size;
          if (totalOrderPayloadBytes > MAX_DOCUMENT_BYTES) throw new Error('Combined order documents exceed the 50 MB limit.');
          formData.append('files', filePayload);
          const isDoubleSided = item.settings.sides === 'Double-sided';
          let pageRangeVal = '';
          if (item.settings.pageSelection === 'Custom Range') {
            const from = item.settings.rangeFrom || 1;
            const to = item.settings.rangeTo || item.totalPages;
            pageRangeVal = (from === to) ? String(from) : `${from}-${to}`;
          } else if (item.settings.pageSelection === 'Selection') {
            const sel = Array.isArray(item.settings.selectedPages) ? item.settings.selectedPages : [];
            pageRangeVal = sel.slice().sort((a, b) => a - b).join(',');
          } else if (item.settings.customPageRange) {
            pageRangeVal = item.settings.customPageRange;
          }
          metadata.push({
            copies: item.settings.copies || 1,
            duplex: isDoubleSided ? 'DUPLEX_LONG_EDGE' : 'SIMPLEX',
            color_mode: item.settings.mode === 'Color' ? 'COLOR' : 'BW',
            page_range: pageRangeVal,
            orientation: (item.settings.orientation || 'Auto').toUpperCase(),
            pages_per_sheet: parseInt(item.settings.pagesPerSheet, 10) || 1
          });
        }
        formData.append('metadata', JSON.stringify(metadata));
        let response;
        try {
          response = await fetch(`/api/k/${encodeURIComponent(kioskID)}/upload`, { method: 'POST', body: formData });
        } catch (_) {
          // The request may have committed. No automatic retry of this non-idempotent endpoint.
          throw new Error('Order response was interrupted. Check the kiosk or ask an attendant before retrying.');
        }
        if (!response.ok) {
          const raw = await response.text().catch(() => '');
          let details = {};
          try { details = JSON.parse(raw) || {}; } catch (_) {}
          if (response.status >= 500) {
            throw new Error('Could not confirm the order. Check the kiosk or ask an attendant before retrying.');
          }
          throw Object.assign(new Error(details.error || raw || 'Order rejected (HTTP ' + response.status + ')'), { code: details.code || '' });
        }
        try {
          data = await response.json();
        } catch (_) {
          throw new Error('Order response was incomplete. Check the kiosk or ask an attendant before retrying.');
        }
        documentCount = metadata.length;
      }
      if (!data?.order_id || !Number.isSafeInteger(data.total_price_paise) || !/^\d{4}$/.test(String(data.display_code || '').trim())) {
        throw new Error(pendingSubmission ? 'The order receipt is incomplete. Retry to retrieve it.' : 'Order receipt is incomplete. Check the kiosk or ask an attendant before retrying.');
      }
      activeOrderId = data.order_id;
      const recoveryToken = (data.recovery_token || data.claim_token || '').trim();
      if (recoveryToken) {
        try {
          sessionStorage.setItem('xeroxgo_recovery_' + activeOrderId, recoveryToken);
          localStorage.setItem('xeroxgo_recovery_' + activeOrderId, recoveryToken);
        } catch (_) { }
      }
      const pinCode = data.display_code ? String(data.display_code).trim() : '';
      if (!pinCode || !/^\d{4}$/.test(pinCode)) {
        throw new Error('Order was created but server returned an invalid or missing 4-digit PIN. Please try again.');
      }
      activeDisplayCode = pinCode;

      if (checkoutDocsCount) {
        checkoutDocsCount.textContent = `${documentCount} file${documentCount > 1 ? 's' : ''}`;
      }
      if (checkoutTotalAmount) {
        const totalPaise = data.total_price_paise;
        checkoutTotalAmount.textContent = formatRupees(totalPaise);
      }

      checkoutSnapshot = null;
      checkoutStatusAvailable = true;
      renderCheckout();
      startOrderStatusPolling(activeOrderId);

      switchView('checkout');
    } catch (orderErr) {
      if ([400, 401, 409, 410].includes(orderErr.status)) savePendingSubmission(null);
      console.error('Order submission error:', orderErr);
      showCartError(orderErr.code ? (orderErr.message || String(orderErr)) : `Could not create order: ${orderErr.message || orderErr}`);
    } finally {
      isSubmittingOrder = false;
      renderCart();
    }
  }

  function renderCheckout() {
    const state = checkoutState(checkoutSnapshot, Date.now(), checkoutStatusAvailable);
    const showPIN = state.showPIN && /^\d{4}$/.test(activeDisplayCode);
    checkoutTitle.textContent = state.title;
    checkoutSubtitle.textContent = state.message;
    if (checkoutIcon.dataset.icon !== state.icon) {
      checkoutIcon.dataset.icon = state.icon;
      const warning = state.icon === 'warning';
      checkoutIconGlyph.classList.toggle('hidden', warning);
      checkoutIconWarning.classList.toggle('hidden', !warning);
      if (!warning) checkoutIconUse.setAttribute('href', `#checkout-icon-${state.icon}`);
    }
    pinDigitBoxes.classList.toggle('hidden', !showPIN);
    pinBoxes.forEach((box, i) => { box.textContent = showPIN ? activeDisplayCode[i] : '-'; });
    btnCopyPin.classList.toggle('hidden', !showPIN);
    btnCopyPin.disabled = !showPIN;
    pinExpiryText.classList.toggle('hidden', !state.expiryText);
    pinExpiryText.textContent = state.expiryText;
    checkoutPaymentNotice.classList.toggle('hidden', !state.showPaymentNotice);
    btnStartNewOrder.classList.toggle('hidden', !state.canStartNewOrder);
    btnStartNewOrder.disabled = !state.canStartNewOrder;

    checkoutProgress.classList.toggle('hidden', state.progress === null && !state.details);
    checkoutProgressTrack.classList.toggle('hidden', state.progress === null);
    checkoutProgressBar.style.width = (state.progress ?? 0) + '%';
    checkoutStatusMsg.textContent = state.details;
    checkoutStatusMsg.classList.toggle('hidden', !state.details);
    checkoutStatusUnavailable.classList.toggle('hidden', checkoutStatusAvailable);

    if (state.countingDown && expiryCountdownTimer === null) {
      const orderId = activeOrderId;
      expiryCountdownTimer = setInterval(() => {
        if (activeOrderId === orderId) renderCheckout();
      }, 1000);
    } else if (!state.countingDown) {
      clearInterval(expiryCountdownTimer);
      expiryCountdownTimer = null;
    }
  }

  function startOrderStatusPolling(orderId) {
    stopOrderStatusPolling?.();
    stopOrderStatusPolling = pollOrderStatus({
      orderId,
      onStatus(data) {
        if (activeOrderId !== orderId) return;
        checkoutSnapshot = data;
        checkoutStatusAvailable = true;
        renderCheckout();
      },
      onUnavailable() {
        if (activeOrderId !== orderId) return;
        checkoutStatusAvailable = false;
        renderCheckout();
      },
    });
  }

  function setupCheckoutEventListeners() {
    btnCopyPin.addEventListener('click', async () => {
      const orderId = activeOrderId;
      const pin = activeDisplayCode;
      const canCopy = () => orderId === activeOrderId && pin === activeDisplayCode &&
        /^\d{4}$/.test(pin) && checkoutState(checkoutSnapshot, Date.now(), checkoutStatusAvailable).showPIN;
      if (!canCopy()) return;
      try {
        await navigator.clipboard.writeText(pin);
        if (!canCopy()) return;
        clearTimeout(copyLabelTimer);
        btnCopyPinLabel.textContent = 'Copied!';
        copyLabelTimer = setTimeout(() => {
          if (activeOrderId === orderId) btnCopyPinLabel.textContent = 'Copy PIN';
        }, 2000);
      } catch (_) {
        if (canCopy()) alert(`PIN: ${pin}`);
      }
    });

    btnStartNewOrder.addEventListener('click', () => {
      if (!checkoutState(checkoutSnapshot, Date.now(), checkoutStatusAvailable).canStartNewOrder) return;
      savePendingSubmission(null);
      stopOrderStatusPolling?.();
      stopOrderStatusPolling = null;
      clearInterval(expiryCountdownTimer);
      expiryCountdownTimer = null;
      clearTimeout(copyLabelTimer);
      btnCopyPinLabel.textContent = 'Copy PIN';
      checkoutSnapshot = null;
      cartItems.forEach(it => {
        if (it.abortController) {
          try { it.abortController.abort(); } catch (_) { }
        }
      });
      cartItems.forEach(it => it.pdfDoc?.destroy?.());
      cartItems = [];
      activeOrderId = null;
      activeDisplayCode = '';
      switchView('cart');
      renderCart();
    });
  }

  function parseSafeAdLinkUrl(rawUrl) {
    if (typeof rawUrl !== 'string') return null;
    const trimmed = rawUrl.trim();
    if (!trimmed) return null;
    try {
      const parsed = new URL(trimmed);
      if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return null;
      if (!parsed.hostname) return null;
      if (parsed.username || parsed.password) return null;
      return parsed.toString();
    } catch (_) {
      return null;
    }
  }

  function defaultBrowserImageLoader(src, timeoutMs) {
    return new Promise((resolve) => {
      if (typeof Image !== 'function') {
        resolve({ ok: false, img: null });
        return;
      }
      const img = new Image();
      let settled = false;
      const timer = setTimeout(() => {
        if (settled) return;
        settled = true;
        img.onload = null;
        img.onerror = null;
        resolve({ ok: false, img: null });
      }, timeoutMs);

      img.onload = () => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        const w = typeof img.naturalWidth === 'number' ? img.naturalWidth : img.width;
        const h = typeof img.naturalHeight === 'number' ? img.naturalHeight : img.height;
        resolve((w > 0 && h > 0) ? { ok: true, img } : { ok: false, img: null });
      };
      img.onerror = () => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        resolve({ ok: false, img: null });
      };
      img.src = src;
    });
  }

  function createBannerController(options) {
    const MAX_AD_SLIDES = 20;
    const MAX_CONCURRENT_AD_IMAGE_LOADS = 4;
    const opts = options || {};
    const trackEl = opts.bannerTrack;
    const dotsEl = opts.bannerDots;
    const closeBtnEl = opts.bannerCloseBtn;
    const containerEl = opts.promoBanner;
    const doc = opts.doc || (typeof document !== 'undefined' ? document : null);
    const fetchFn = opts.fetchImpl || (typeof fetch === 'function' ? fetch : null);
    const setIntervalFn = opts.setIntervalImpl || setInterval;
    const clearIntervalFn = opts.clearIntervalImpl || clearInterval;
    const timeoutMs = (typeof opts.timeoutMs === 'number' && opts.timeoutMs > 0) ? opts.timeoutMs : 5000;
    const loadImageFn = opts.loadImageImpl || ((src) => defaultBrowserImageLoader(src, timeoutMs));

    if (!trackEl || !dotsEl || !doc) return null;

    let currentSlide = 0;
    let carouselTimer = null;
    let dismissed = false;
    let activeAbortController = null;

    function stopTimer() {
      if (carouselTimer !== null) {
        clearIntervalFn(carouselTimer);
        carouselTimer = null;
      }
    }

    function setSlide(idx) {
      const slides = trackEl.children;
      const dots = dotsEl.children;
      if (!slides || slides.length === 0) return;
      currentSlide = ((idx % slides.length) + slides.length) % slides.length;
      trackEl.style.transform = `translateX(-${currentSlide * 100}%)`;
      Array.from(dots).forEach((dot, i) => {
        dot.classList.toggle('active', i === currentSlide);
      });
    }

    function bindDots() {
      Array.from(dotsEl.children).forEach((dot, idx) => {
        dot.addEventListener('click', () => setSlide(idx));
      });
    }

    function rebuildIndicators(count) {
      while (dotsEl.firstChild) {
        dotsEl.removeChild(dotsEl.firstChild);
      }
      for (let i = 0; i < count; i += 1) {
        const dot = doc.createElement('span');
        dot.className = i === 0 ? 'indicator active' : 'indicator';
        dotsEl.appendChild(dot);
      }
      bindDots();
    }

    function startTimerIfNeeded() {
      stopTimer();
      if (dismissed) return;
      if (!trackEl.children || trackEl.children.length <= 1) return;
      carouselTimer = setIntervalFn(() => {
        setSlide(currentSlide + 1);
      }, 5000);
    }

    function buildCustomSlideElement(ad, preloadedImg) {
      const safeLink = parseSafeAdLinkUrl(ad.link_url);
      const slideEl = doc.createElement(safeLink ? 'a' : 'div');
      slideEl.className = 'banner-slide banner-slide--image';
      if (safeLink) {
        slideEl.href = safeLink;
        slideEl.target = '_blank';
        slideEl.rel = 'noopener noreferrer';
      }

      let imgEl = preloadedImg;
      if (!imgEl) {
        imgEl = doc.createElement('img');
        imgEl.src = ad.mobile_image_url;
      }
      imgEl.className = 'banner-image';
      imgEl.alt = (typeof ad.title === 'string' && ad.title.trim()) ? ad.title.trim() : 'Advertisement';
      slideEl.appendChild(imgEl);
      return slideEl;
    }

    async function loadImagesBounded(candidates) {
      const results = new Array(candidates.length).fill(null);
      let nextIdx = 0;
      const workerCount = Math.min(MAX_CONCURRENT_AD_IMAGE_LOADS, candidates.length);

      async function worker() {
        while (!dismissed) {
          const idx = nextIdx;
          nextIdx += 1;
          if (idx >= candidates.length) return;
          try {
            const res = await Promise.resolve(loadImageFn(candidates[idx].mobile_image_url));
            if (res === true) {
              results[idx] = { ok: true, img: null };
            } else if (res && res.ok === true) {
              results[idx] = { ok: true, img: res.img || null };
            }
          } catch (_) {
            results[idx] = null;
          }
        }
      }

      await Promise.all(Array.from({ length: workerCount }, () => worker()));
      return results;
    }

    async function loadCustomAds() {
      if (!fetchFn || dismissed) return;
      const ctrl = typeof AbortController === 'function' ? new AbortController() : null;
      activeAbortController = ctrl;
      const timeoutHandle = ctrl ? setTimeout(() => ctrl.abort(), timeoutMs) : null;

      try {
        const resp = await fetchFn('/api/ads', ctrl ? { signal: ctrl.signal } : undefined);
        if (dismissed || !resp || !resp.ok) return;
        const manifest = await resp.json();
        if (dismissed || !Array.isArray(manifest)) return;

        const candidates = manifest.filter((ad) => {
          return ad && ad.is_active === true && isValidMobileAdImagePath(ad.mobile_image_url);
        }).slice(0, MAX_AD_SLIDES);
        if (candidates.length === 0 || dismissed) return;

        const loadedResults = await loadImagesBounded(candidates);
        if (dismissed) return;

        const validEntries = [];
        for (let i = 0; i < candidates.length; i += 1) {
          if (loadedResults[i] && loadedResults[i].ok) {
            validEntries.push({ ad: candidates[i], img: loadedResults[i].img });
          }
        }
        if (validEntries.length === 0) return;

        while (trackEl.firstChild) {
          trackEl.removeChild(trackEl.firstChild);
        }
        validEntries.forEach(({ ad, img }) => {
          trackEl.appendChild(buildCustomSlideElement(ad, img));
        });
        rebuildIndicators(validEntries.length);
        setSlide(0);
        startTimerIfNeeded();
      } catch (_) {
        // Keep existing static gradient slides when manifest fetch or parsing fails.
      } finally {
        if (timeoutHandle !== null) clearTimeout(timeoutHandle);
        if (activeAbortController === ctrl) activeAbortController = null;
      }
    }

    setSlide(0);
    bindDots();
    startTimerIfNeeded();

    if (closeBtnEl && containerEl) {
      closeBtnEl.addEventListener('click', () => {
        dismissed = true;
        stopTimer();
        if (activeAbortController) {
          activeAbortController.abort();
          activeAbortController = null;
        }
        containerEl.style.display = 'none';
      });
    }

    const loadPromise = loadCustomAds();

    return {
      loadPromise,
      setSlide,
      isDismissed: () => dismissed,
      hasActiveTimer: () => carouselTimer !== null
    };
  }

  // --- Banner & PWA Setup ---
  function setupBanner() {
    if (!bannerTrack || !bannerDots) return null;
    if (bannerTrack.children.length === 0) return null;
    return createBannerController({
      bannerTrack,
      bannerDots,
      bannerCloseBtn,
      promoBanner
    });
  }

  function setupPwa() {
    window.addEventListener('beforeinstallprompt', (e) => {
      e.preventDefault();
      deferredPwaPrompt = e;
      if (pwaInstallBanner) pwaInstallBanner.classList.remove('hidden');
    });

    if (pwaDismissBtn && pwaInstallBanner) {
      pwaDismissBtn.addEventListener('click', () => {
        pwaInstallBanner.classList.add('hidden');
        if (pwaMiniPill) pwaMiniPill.classList.remove('hidden');
      });
    }

    if (pwaInstallBtn) {
      pwaInstallBtn.addEventListener('click', async () => {
        if (deferredPwaPrompt) {
          deferredPwaPrompt.prompt();
          deferredPwaPrompt = null;
        } else if (pwaGuideModal) {
          pwaGuideModal.classList.remove('hidden');
        }
      });
    }

    if (pwaModalCloseBtn && pwaGuideModal) {
      pwaModalCloseBtn.addEventListener('click', () => pwaGuideModal.classList.add('hidden'));
    }
    if (pwaModalGotItBtn && pwaGuideModal) {
      pwaModalGotItBtn.addEventListener('click', () => pwaGuideModal.classList.add('hidden'));
    }
  }

  // --- Drag & Drop / File Input Setup ---
  function setupUploadInputs() {
    if (fileInput) {
      fileInput.addEventListener('change', (e) => {
        if (e.target.files && e.target.files.length > 0) {
          handleFiles(Array.from(e.target.files));
          fileInput.value = '';
        }
      });
    }

    if (cartUploadCard) {
      // Prevent opening file picker if clicking on an alert inside the card
      cartUploadCard.addEventListener('click', (e) => {
        if (e.target.closest('#cart-alert')) {
          e.preventDefault();
        }
      });

      // Keyboard accessibility (Enter or Space triggers file picker)
      cartUploadCard.addEventListener('keydown', (e) => {
        if (e.key === 'Enter' || e.key === ' ') {
          e.preventDefault();
          if (fileInput) fileInput.click();
        }
      });

      cartUploadCard.addEventListener('dragover', (e) => {
        e.preventDefault();
        cartUploadCard.classList.add('dragover');
      });
      cartUploadCard.addEventListener('dragleave', () => {
        cartUploadCard.classList.remove('dragover');
      });
      cartUploadCard.addEventListener('drop', (e) => {
        e.preventDefault();
        cartUploadCard.classList.remove('dragover');
        if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files.length > 0) {
          handleFiles(Array.from(e.dataTransfer.files));
        }
      });
    }

    if (btnReviewOrder) {
      btnReviewOrder.addEventListener('click', submitOrder);
    }
  }

  // --- Initialization ---
  function init() {
    if (devMode || window.__PORTAL_TEST__ || window.location.hostname === 'localhost' || window.location.hostname === '127.0.0.1') {
      window.__portal = {
        getCartItems: () => cartItems,
        setCartItems: (items) => {
          cartItems.length = 0;
          items.forEach(it => cartItems.push(it));
        },
        renderCart,
        submitOrder,
        renderPreviewSheet,
        calculateDocPrice,
        fetchPricing,
        setPricingConfig,
        formatRupees,
        switchView,
        openSettings,
        createAvailabilityController,
        handleFiles,
        processDocItem,
        retryDoc,
        removeDoc,
        MAX_DOCUMENT_BYTES
      };
    }
    setupBanner();
    setupPwa();
    setupUploadInputs();
    setupSettingsEventListeners();
    setupPreviewEventListeners();
    setupCheckoutEventListeners();
    try {
      const saved = JSON.parse(sessionStorage.getItem(submissionStorageKey));
      if (saved?.kioskID === kioskID && typeof saved.key === 'string' && typeof saved.payload === 'string') {
        pendingSubmission = saved;
        submitOrder();
      }
    } catch (_) { }
    renderCart();
    fetchPricing();

    const availabilityBarrier = document.getElementById('availability-barrier');
    const availabilitySpinner = document.getElementById('availability-spinner');
    const availabilityTitle = document.getElementById('availability-title');
    const availabilityDesc = document.getElementById('availability-desc');
    const availabilityRetryBtn = document.getElementById('availability-retry-btn');
    const availabilityStatusBanner = document.getElementById('availability-status-banner');
    const portalSections = [viewCart, viewSettings, viewPreview, viewCheckout, pwaInstallBanner, pwaMiniPill, pwaGuideModal];

    const AVAILABILITY_MESSAGES = {
      CHECKING: {
        title: 'Checking kiosk availability...',
        desc: 'Please wait a moment.',
        banner: 'Checking kiosk availability...'
      },
      MAINTENANCE_ACTIVE: {
        title: 'Kiosk is in maintenance mode.',
        desc: 'Service will resume automatically once maintenance is complete.',
        banner: 'Kiosk is in maintenance mode. Your documents remain in this page, and you can place your order once it is ready.'
      },
      PAPER_UNKNOWN: {
        title: 'Kiosk paper tray needs attention.',
        desc: 'Service will resume automatically once the kiosk is ready.',
        banner: 'Kiosk paper supply needs attention. Your documents remain in this page, and you can place your order once it is ready.'
      },
      INSUFFICIENT_PAPER: {
        title: 'Kiosk is out of paper.',
        desc: 'Service will resume automatically once the tray is refilled.',
        banner: 'Kiosk is out of paper. Your documents remain in this page, and you can place your order once the tray is refilled.'
      },
      PRINTER_OFFLINE: {
        title: 'Kiosk is currently offline.',
        desc: 'Service will resume automatically once the kiosk reconnects.',
        banner: 'Kiosk is currently offline. Your documents remain in this page, and you can place your order once it reconnects.'
      },
      DEFAULT: {
        title: 'Temporarily unavailable. Please try again shortly.',
        desc: 'Service will resume automatically once the kiosk is ready.',
        banner: 'Kiosk availability could not be verified right now. Your documents remain in this page, and you can place your order once it is ready.'
      }
    };

    function getAvailabilityMessage(snap) {
      if (snap.connectivity === 'CHECKING' && snap.readiness === 'UNKNOWN') {
        return AVAILABILITY_MESSAGES.CHECKING;
      }
      return AVAILABILITY_MESSAGES[snap.code] || AVAILABILITY_MESSAGES.DEFAULT;
    }

    function applyAvailabilityPresentation() {
      if (!availabilityCtrl || window.__PORTAL_TEST__) {
        return;
      }
      const snap = availabilityCtrl.getSnapshot();
      const workActive = hasCustomerWork();
      const showBarrier = !snap.portalTesting && !workActive && !snap.isReady;
      const msg = getAvailabilityMessage(snap);

      for (const el of portalSections) {
        if (!el) continue;
        el.inert = showBarrier;
        if (typeof el.setAttribute === 'function' && typeof el.removeAttribute === 'function') {
          if (showBarrier) {
            el.setAttribute('aria-hidden', 'true');
          } else {
            el.removeAttribute('aria-hidden');
          }
        }
      }
      if (availabilityBarrier) {
        availabilityBarrier.classList.toggle('hidden', !showBarrier);
      }
      if (showBarrier) {
        const isChecking = snap.connectivity === 'CHECKING' && snap.readiness === 'UNKNOWN';
        if (availabilitySpinner) {
          availabilitySpinner.classList.toggle('hidden', !isChecking);
        }
        if (availabilityTitle) {
          availabilityTitle.textContent = msg.title;
        }
        if (availabilityDesc) {
          availabilityDesc.textContent = msg.desc;
        }
        if (availabilityRetryBtn) {
          availabilityRetryBtn.classList.toggle('hidden', isChecking);
          availabilityRetryBtn.disabled = snap.inFlight;
        }
      }
      if (availabilityStatusBanner) {
        const showBanner = (workActive || snap.portalTesting) && !snap.isReady && !activeOrderId;
        availabilityStatusBanner.classList.toggle('hidden', !showBanner);
        availabilityStatusBanner.textContent = showBanner
          ? (snap.portalTesting ? 'Development mode: prepare documents now; ordering requires a ready kiosk.' : msg.banner)
          : '';
      }
    }

    applyAvailabilityPresentationFn = applyAvailabilityPresentation;

    if (availabilityBarrier && !window.__PORTAL_TEST__) {
      availabilityCtrl = createAvailabilityController({
        kioskId: kioskID,
        onStateChange: () => {
          updateOrderButtonEligibility();
          applyAvailabilityPresentation();
        }
      });
      if (availabilityRetryBtn) {
        availabilityRetryBtn.addEventListener('click', () => {
          if (availabilityCtrl) {
            availabilityRetryBtn.disabled = true;
            availabilityCtrl.retryNow();
          }
        });
      }
      applyAvailabilityPresentation();
      availabilityCtrl.start();
    }
  }

  if (typeof document !== 'undefined') {
    if (document.readyState === 'loading') {
      document.addEventListener('DOMContentLoaded', init);
    } else {
      init();
    }
  }
})();
