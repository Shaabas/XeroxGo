// @ts-check
const test = require('node:test');
const assert = require('node:assert/strict');

const activeIntervals = new Set();
const origSetInterval = global.setInterval;
global.setInterval = (...args) => {
  const id = origSetInterval(...args);
  activeIntervals.add(id);
  if (id && typeof id.unref === 'function') id.unref();
  return id;
};
test.after(() => {
  for (const id of activeIntervals) {
    clearInterval(id);
  }
  activeIntervals.clear();
});

// Minimal mock DOM for portal.js lifecycle testing
const mockElements = {};
function createMockElement(id) {
  const listeners = {};
  const classes = new Set();
  return {
    id,
    className: '',
    classList: {
      add: (...cls) => cls.forEach(c => classes.add(c)),
      remove: (...cls) => cls.forEach(c => classes.delete(c)),
      contains: (c) => classes.has(c),
      toggle: (c, force) => {
        if (force === undefined) {
          if (classes.has(c)) { classes.delete(c); return false; }
          classes.add(c); return true;
        }
        if (force) classes.add(c); else classes.delete(c);
        return Boolean(force);
      }
    },
    addEventListener: (ev, fn) => {
      if (!listeners[ev]) listeners[ev] = [];
      listeners[ev].push(fn);
    },
    trigger: (ev, eventObj) => {
      (listeners[ev] || []).forEach(fn => fn(eventObj || { preventDefault: () => {}, stopPropagation: () => {} }));
    },
    appendChild: () => {},
    querySelector: () => createMockElement('child'),
    querySelectorAll: () => [],
    closest: () => null,
    getContext: () => ({
      clearRect: () => {},
      drawImage: () => {},
      fillRect: () => {},
      fillText: () => {},
      save: () => {},
      restore: () => {},
      scale: () => {},
      setTransform: () => {},
      translate: () => {}
    }),
    setAttribute: () => {},
    removeAttribute: () => {},
    children: [],
    dataset: { devMode: 'true', kioskId: 'kiosk-test' },
    style: {},
    innerHTML: '',
    textContent: '',
    value: '',
    disabled: false
  };
}

global.document = {
  readyState: 'complete',
  addEventListener: () => {},
  getElementById: (id) => mockElements[id] || (mockElements[id] = createMockElement(id)),
  querySelector: (sel) => mockElements[sel] || (mockElements[sel] = createMockElement(sel)),
  querySelectorAll: () => [],
  createElement: (tag) => createMockElement(tag)
};

global.window = {
  __PORTAL_TEST__: true,
  location: { pathname: '/k/kiosk-test', search: '' },
  scrollTo: () => {},
  addEventListener: () => {},
  document: global.document,
  pdfjsLib: {
    getDocument: ({ data }) => ({
      promise: Promise.resolve({
        numPages: data && data._testNumPages ? data._testNumPages : 1,
        getPage: async () => ({
          getViewport: () => ({ width: 595, height: 842 }),
          render: () => ({ promise: Promise.resolve(), cancel: () => {} })
        })
      })
    })
  }
};

global.Blob = class MockBlob {
  constructor(parts, opts) {
    this.parts = parts;
    this.type = opts ? opts.type : '';
    this.size = parts.reduce((acc, p) => acc + (p.byteLength || p.length || 0), 0);
  }
};

global.File = class MockFile {
  constructor(parts, name, opts) {
    this.name = name;
    this.type = opts ? opts.type : '';
    this.size = parts.reduce((acc, p) => acc + (p.byteLength || p.length || 0), 0);
  }
};

global.FormData = class MockFormData {
  constructor() {
    this.entries = [];
  }
  append(k, v) {
    this.entries.push([k, v]);
  }
  has(k) {
    return this.entries.some(([key]) => key === k);
  }
  getAll(k) {
    return this.entries.filter(([key]) => key === k).map(([, v]) => v);
  }
};

global.window.location.hostname = 'localhost';
global.sessionStorage = {
  values: new Map(),
  setItem(key, value) { this.values.set(key, value); },
  getItem(key) { return this.values.get(key) || null; },
  removeItem(key) { this.values.delete(key); }
};
global.localStorage = global.sessionStorage;
const reply = (body, status = 200) => ({ ok: status < 400, status, json: async () => body, text: async () => JSON.stringify(body) });
let requests = [];
const defaultFetch = async (url, options = {}) => {
  requests.push([options.method || 'GET', url]);
  const id = /^\/api\/orders\/([^/]+)\/status$/.exec(url)?.[1];
  if (id) return reply({ order_id: id, status: 'COMPLETED' });
  return reply({}, 404);
};
global.fetch = defaultFetch;
test.beforeEach(() => { global.fetch = defaultFetch; requests = []; });
require('./portal.js');
const portal = window.__portal;
async function startNewOrderAfterStatus() {
  await new Promise(resolve => setImmediate(resolve));
  const button = document.getElementById('btn-start-new-order');
  assert.equal(button.disabled, false);
  button.trigger('click');
}

function resetPricingWithDuplex(duplexEnabled) {
  portal.setPricingConfig({
    bw_simplex_price_paise: 300,
    bw_duplex_price_paise: 500,
    color_simplex_price_paise: 800,
    color_duplex_price_paise: 1000,
    color_enabled: true,
    duplex_enabled: duplexEnabled
  });
}

function makeFakePdfFile(name, sizeBytes, numPages) {
  return {
    name,
    size: sizeBytes,
    type: 'application/pdf',
    arrayBuffer: async () => {
      const buf = new ArrayBuffer(Math.min(sizeBytes, 64));
      return {
        byteLength: sizeBytes,
        slice: () => ({ _testNumPages: numPages, byteLength: sizeBytes })
      };
    }
  };
}

test('1. Single-page document defaults to simplex', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);

  const file = makeFakePdfFile('one-page.pdf', 1024, 1);
  await portal.handleFiles([file]);
  await new Promise(r => setTimeout(r, 20));

  const items = portal.getCartItems();
  assert.equal(items.length, 1);
  assert.equal(items[0].status, 'ready');
  assert.equal(items[0].totalPages, 1);
  assert.equal(items[0].settings.sides, 'Single-sided');
  assert.equal(items[0].totalSheets, 1);
  assert.equal(items[0].pricePaise, 300);
  assert.ok(!requests.some(([, url]) => url.startsWith('/api/drafts') || url.endsWith('/upload') || url.startsWith('/api/conversions')));
});

test('2. Multi-page document defaults to simplex', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);

  const file = makeFakePdfFile('five-pages.pdf', 4096, 5);
  await portal.handleFiles([file]);
  await new Promise(r => setTimeout(r, 20));

  const items = portal.getCartItems();
  assert.equal(items.length, 1);
  assert.equal(items[0].status, 'ready');
  assert.equal(items[0].totalPages, 5);
  assert.equal(items[0].settings.sides, 'Single-sided');
  assert.equal(items[0].totalSheets, 5);
  assert.equal(items[0].pricePaise, 1500);
});

test('3. Reset Settings restores simplex for multi-page document', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);

  const file = makeFakePdfFile('multi.pdf', 2048, 4);
  await portal.handleFiles([file]);
  await new Promise(r => setTimeout(r, 20));

  const doc = portal.getCartItems()[0];
  doc.settings.sides = 'Double-sided';

  portal.openSettings(doc.id);
  const cardSideDouble = document.getElementById('card-side-double');
  const cardSideSingle = document.getElementById('card-side-single');
  assert.equal(cardSideDouble.classList.contains('active'), true);

  const btnReset = document.getElementById('menu-opt-reset');
  btnReset.trigger('click');

  assert.equal(cardSideSingle.classList.contains('active'), true);
  assert.equal(cardSideDouble.classList.contains('active'), false);

  const btnSave = document.getElementById('btn-save-doc-settings');
  btnSave.trigger('click');
  assert.equal(doc.settings.sides, 'Single-sided');
});

test('4. Explicit duplex selection still works when supported and submits DUPLEX_LONG_EDGE', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);

  const file = makeFakePdfFile('duplex-doc.pdf', 2048, 4);
  await portal.handleFiles([file]);
  await new Promise(r => setTimeout(r, 20));

  const doc = portal.getCartItems()[0];
  assert.equal(doc.settings.sides, 'Single-sided');

  portal.openSettings(doc.id);
  document.getElementById('card-side-double').trigger('click');
  document.getElementById('btn-save-doc-settings').trigger('click');

  assert.equal(doc.settings.sides, 'Double-sided');
  assert.equal(doc.pricePaise, 1000);

  let capturedFormData = null;
  global.fetch = async (url, opts) => {
    if (url === '/api/k/kiosk-test/upload') {
      capturedFormData = opts.body;
      return {
        ok: true,
        json: async () => ({
          state: 'ACCEPTED',
          order_id: 'ord_test_1',
          display_code: '1234',
          pin_expires_at: new Date(Date.now() + 600000).toISOString(),
          total_price_paise: 1000
        })
      };
    }
    return defaultFetch(url, opts);
  };

  await portal.submitOrder();
  assert.ok(capturedFormData, 'Order upload request must be sent');
  const payload = JSON.parse(capturedFormData.getAll('metadata')[0]);
  assert.equal(payload[0].duplex, 'DUPLEX_LONG_EDGE');
  assert.equal(capturedFormData.getAll('files').length, 1);
  await startNewOrderAfterStatus();
});

test('5 & 6. File size below 50 MB and exactly 50,000,000 bytes are accepted', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);

  const below = makeFakePdfFile('below.pdf', 49_999_999, 1);
  const exact = makeFakePdfFile('exact.pdf', 50_000_000, 1);

  await portal.handleFiles([below, exact]);
  await new Promise(r => setTimeout(r, 20));

  const items = portal.getCartItems();
  assert.equal(items.length, 2);
  assert.equal(items[0].status, 'ready');
  assert.equal(items[1].status, 'ready');
});

test('7 & 12. 50 MB + 1 byte is rejected for PDF, Office, and Image, preserving existing valid cart items', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);

  const validFile = makeFakePdfFile('valid.pdf', 1024, 2);
  await portal.handleFiles([validFile]);
  await new Promise(r => setTimeout(r, 20));
  assert.equal(portal.getCartItems().length, 1);

  let fetchCalled = false;
  global.fetch = async () => {
    fetchCalled = true;
    return { ok: false };
  };

  const oversizedPdf = makeFakePdfFile('huge.pdf', 50_000_001, 1);
  const oversizedDocx = { name: 'huge.docx', size: 50_000_001, type: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document' };
  const oversizedPng = { name: 'huge.png', size: 50_000_001, type: 'image/png' };

  await portal.handleFiles([oversizedPdf, oversizedDocx, oversizedPng]);
  await new Promise(r => setTimeout(r, 20));

  assert.equal(fetchCalled, false, 'Oversized files must be rejected before conversion/upload fetch');
  const items = portal.getCartItems();
  assert.equal(items.length, 1, 'Existing valid cart item must survive oversized-file rejection');
  assert.equal(items[0].name, 'valid.pdf');

  const cartAlert = document.getElementById('cart-alert');
  assert.equal(cartAlert.classList.contains('hidden'), false, 'Cart alert must be visible');
});

test('10 & 12. Combined order payload exceeding 50 MB is rejected before upload while preserving cart', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);

  const fileA = makeFakePdfFile('partA.pdf', 26_000_000, 1);
  const fileB = makeFakePdfFile('partB.pdf', 26_000_000, 1);
  await portal.handleFiles([fileA, fileB]);
  await new Promise(r => setTimeout(r, 20));

  assert.equal(portal.getCartItems().length, 2);

  let uploadCalled = false;
  global.fetch = async () => {
    uploadCalled = true;
    return { ok: true, json: async () => ({}) };
  };

  await portal.submitOrder();

  assert.equal(uploadCalled, false, 'Combined > 50 MB order must be rejected before upload fetch');
  assert.equal(portal.getCartItems().length, 2, 'Valid cart items must be preserved on combined-size rejection');
  const cartAlert = document.getElementById('cart-alert');
  assert.equal(cartAlert.classList.contains('hidden'), false);
  assert.match(cartAlert.textContent, /50 MB/);
});


test('Failed document prevents whole-cart submission; removing it restores readiness', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);
  const bad = { ...makeFakePdfFile('bad.pdf', 1024, 1), arrayBuffer: async () => { throw new Error('read failed'); } };
  await portal.handleFiles([makeFakePdfFile('good.pdf', 1024, 2), bad]);
  await new Promise(r => setTimeout(r, 20));
  const [good, failed] = portal.getCartItems();
  assert.equal(good.status, 'ready');
  assert.equal(failed.status, 'error');
  await portal.submitOrder();
  assert.ok(!requests.some(([, url]) => url.endsWith('/upload')));
  portal.removeDoc(failed.id);
  assert.equal(portal.getCartItems().length, 1);
});

test('Local image conversion and Office conversion use prepared PDF payloads without drafts', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);
  const prepared = { byteLength: 20, slice: () => ({ _testNumPages: 1, byteLength: 20 }) };
  window.PDFLib = { PDFDocument: { create: async () => ({
    addPage: () => ({ drawImage: () => {} }),
    embedPng: async () => ({ scaleToFit: () => ({ width: 10, height: 10 }) }),
    save: async () => prepared
  }) } };
  global.fetch = async (url, options = {}) => {
    if (url === '/api/conversions') {
      requests.push(['POST', url]);
      return reply({ job_id: 'conv_test', token: 'test', status: 'completed' });
    }
    if (url.startsWith('/api/conversions/conv_test/pdf')) {
      requests.push(['GET', url]);
      return { ok: true, arrayBuffer: async () => prepared };
    }
    return defaultFetch(url, options);
  };
  await portal.handleFiles([
    { ...makeFakePdfFile('picture.png', 20, 1), type: 'image/png' },
    { ...makeFakePdfFile('document.docx', 20, 1), type: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document' }
  ]);
  await new Promise(r => setTimeout(r, 20));
  assert.deepEqual(portal.getCartItems().map(d => d.status), ['ready', 'ready']);
  assert.equal(requests.filter(([, url]) => url === '/api/conversions').length, 1);
  assert.ok(!requests.some(([, url]) => url.startsWith('/api/drafts')));
  let payload;
  global.fetch = async (url, opts) => {
    if (url.endsWith('/upload')) {
      payload = opts.body;
      return reply({ order_id: 'converted_order', display_code: '4321', documents_count: 2, total_price_paise: 600, pin_expires_at: new Date(Date.now() + 600000).toISOString() });
    }
    return defaultFetch(url, opts);
  };
  await portal.submitOrder();
  assert.deepEqual(payload.getAll('files').map(f => f.name), ['picture.pdf', 'document.pdf']);
  await startNewOrderAfterStatus();
});

test('An interrupted multipart response is not automatically retried', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);
  await portal.handleFiles([makeFakePdfFile('one.pdf', 20, 1)]);
  await new Promise(r => setTimeout(r, 20));
  let submissions = 0;
  global.fetch = async (url, opts) => {
    if (url.endsWith('/upload')) { submissions++; throw new Error('network error'); }
    return defaultFetch(url, opts);
  };
  await Promise.all([portal.submitOrder(), portal.submitOrder()]);
  assert.equal(submissions, 1);
  assert.match(document.getElementById('cart-alert').textContent, /before retrying/);
  assert.equal(portal.getCartItems().length, 1);
});
