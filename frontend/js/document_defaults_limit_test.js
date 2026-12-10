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
    dataset: { devMode: 'true', kioskId: 'kiosk-test', documentUploadOrigin: 'https://uploads.example' },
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
    getDocument: ({ url }) => ({
      promise: Promise.resolve({
        numPages: Number(new URL(url).searchParams.get("pages")),
        getPage: async () => ({
          getViewport: () => ({ width: 595, height: 842 }),
          render: () => ({ promise: Promise.resolve(), cancel: () => {} })
        })
      })
    })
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
const admitted = new Map();
let uploadCount = 0;
const defaultFetch = async (url, options = {}) => {
  requests.push([options.method || 'GET', url]);
  if (url === '/api/drafts') return reply({ draft_id: 'draft' }, 201);
  if (url === '/api/drafts/documents') {
    const data = JSON.parse(options.body);
    admitted.set(data.document_id, { state: 'UPLOADING', upload_active: false });
    return reply({ upload_token: data.document_id }, 201);
  }
  if (url === 'https://uploads.example/api/document-upload') {
    uploadCount++;
    const id = options.headers.Authorization.slice(7);
    const file = options.body;
    admitted.set(id, file.name === 'bad.pdf' ? { state: 'FAILED', failure_reason: 'Invalid PDF' } : {
      state: 'VERIFIED_SOURCE', page_count: file.pages, source_size_bytes: file.size,
      source_pdf_url: 'https://storage.example/signed?pages=' + file.pages,
      source_pdf_expires_at: new Date(Date.now() + 900000).toISOString(),
    });
    return reply({}, 202);
  }
  const documentId = /^\/api\/drafts\/documents\/(doc_[a-f0-9]+)$/.exec(url)?.[1];
  if (documentId) {
    if (options.method === 'DELETE') { admitted.delete(documentId); return reply({}); }
    return admitted.has(documentId) ? reply(admitted.get(documentId)) : reply({}, 404);
  }
  const id = /^\/api\/orders\/([^/]+)\/status$/.exec(url)?.[1];
  if (id) return reply({ order_id: id, status: 'COMPLETED' });
  return reply({}, 404);
};
global.crypto = require('node:crypto').webcrypto;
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
    pages: numPages,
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
  assert.ok(requests.some(([, url]) => url === 'https://uploads.example/api/document-upload'));
  assert.ok(!requests.some(([, url]) => url.endsWith('/upload') || url.startsWith('/api/conversions')));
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
    if (url === '/api/drafts/submissions') {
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
  const payload = JSON.parse(capturedFormData);
  assert.equal(payload.documents[0].options.duplex, 'DUPLEX_LONG_EDGE');
  assert.equal(payload.documents.length, 1);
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
  assert.ok(!requests.some(([, url]) => url === '/api/drafts/submissions'));
  portal.removeDoc(failed.id);
  assert.equal(portal.getCartItems().length, 1);
});

test('Mixed formats use the original upload path and reference-only submission', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);
  const uploads = [];
  global.fetch = async (url, options) => {
    if (url === 'https://uploads.example/api/document-upload') uploads.push(options.body.name);
    return defaultFetch(url, options);
  };
  await portal.handleFiles([makeFakePdfFile('picture.png', 20, 1), makeFakePdfFile('document.docx', 20, 1)]);
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(uploads, ['picture.png', 'document.docx']);
  assert.deepEqual(portal.getCartItems().map(doc => doc.status), ['ready','ready']);
  let payload;
  global.fetch = async (url, options) => {
    if (url === '/api/drafts/submissions') {
      payload = JSON.parse(options.body);
      return reply({ state: 'ACCEPTED', order_id: 'converted_order', display_code: '4321', total_price_paise: 600 });
    }
    return defaultFetch(url,options);
  };
  await portal.submitOrder();
  assert.deepEqual(payload.documents.map(doc => doc.document_id), portal.getCartItems().map(doc => doc.id));
  await startNewOrderAfterStatus();
});

test('Lost upload and submission responses use authoritative status and a stable key', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);
  const keys = [];
  const before = uploadCount;
  global.fetch = async (url, options) => {
    if (url === 'https://uploads.example/api/document-upload') {
      await defaultFetch(url,options);
      throw new Error('response lost');
    }
    if (url === '/api/drafts/submissions') {
      keys.push(options.headers['Idempotency-Key']);
      if (keys.length === 1) throw new Error('response lost');
      return reply({ state: 'ACCEPTED', order_id: 'lost_order', display_code: '1234', total_price_paise: 300 });
    }
    return defaultFetch(url, options);
  };
  await portal.handleFiles([makeFakePdfFile('one.pdf', 20, 1)]);
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(portal.getCartItems()[0].status, 'ready');
  assert.equal(uploadCount, before + 1);
  await Promise.all([portal.submitOrder(), portal.submitOrder()]);
  await portal.submitOrder();
  assert.equal(keys.length, 2);
  assert.equal(keys[0], keys[1]);
  await startNewOrderAfterStatus();
});
