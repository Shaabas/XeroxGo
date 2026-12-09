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

global.crypto = require('node:crypto').webcrypto;
const uploadModule = require('./independent_upload.js');
window.XeroxGoIndependentUpload = uploadModule;
const reply = (body, status = 200) => ({ ok: status < 400, status, json: async () => body });
let admissionSeq = 0;
let uploadCount = 0;
let failTus = false;
let heldFile = '';
let startedHeldUpload;
let abortedTus = false;
const uploadedPages = new Map();
const admitted = new Map();
window.tus = class {};
window.tus.Upload = class {
  constructor(file, options) { this.file = file; this.options = options; }
  start() {
    uploadCount++;
    if (this.file.name === heldFile) {
      startedHeldUpload();
      return;
    }
    if (failTus) {
      failTus = false;
      this.options.onError(new Error('upload connection lost'));
      return;
    }
    uploadedPages.set(this.options.metadata.objectName, this.file.pages);
    this.options.onProgress(this.file.size, this.file.size);
    this.options.onSuccess();
  }
  async abort() { abortedTus = true; }
};
global.window.location.hostname = 'localhost';
global.sessionStorage = {
  values: new Map(),
  setItem(key, value) { this.values.set(key, value); },
  getItem(key) { return this.values.get(key) || null; },
  removeItem(key) { this.values.delete(key); }
};
let requests = [];
const draftFetch = async (url, options = {}) => {
  const method = options.method || 'GET';
  requests.push([method, url]);
  if (url === '/api/drafts' && method === 'POST') return reply({ draft_id: 'draft' }, 201);
  if (url === '/api/drafts/documents' && method === 'POST') {
    const body = JSON.parse(options.body);
    const id = 'doc_' + ++admissionSeq;
    const object = 'drafts/draft/' + id + '/att/source';
    admitted.set(id, object);
    return reply({ draft_id: 'draft', document_id: id, attempt_id: 'att', object_key: object,
      expected_size_bytes: body.expected_size_bytes, expected_sha256: body.expected_sha256,
      upload: { bucket: 'documents', token: 'signed', endpoint: 'https://example.storage.supabase.co/storage/v1/upload/resumable/sign' }
    }, 201);
  }
  const match = /^\/api\/drafts\/documents\/(doc_\d+)(?:\/(complete|source\.pdf))?$/.exec(url);
  if (match) {
    const id = match[1];
    if (method === 'DELETE') return reply({});
    const pages = uploadedPages.get(admitted.get(id));
    if (match[2] === 'source.pdf') return { ...reply({}), arrayBuffer: async () => ({ _testNumPages: pages }) };
    return reply({ state: pages ? 'VERIFIED_SOURCE' : 'UPLOADING', draft_id: 'draft', document_id: id, attempt_id: 'att', page_count: pages });
  }
  const orderId = /^\/api\/orders\/([^/]+)\/status$/.exec(url)?.[1];
  if (orderId === 'ord_test_1') {
    return reply({ order_id: orderId, status: 'PENDING_PAYMENT', pin_expired: true, can_start_new_order: true });
  }
  if (orderId) return reply({ order_id: orderId, status: 'COMPLETED' });
  return reply({}, 404);
};

global.fetch = draftFetch;
test.beforeEach(() => { global.fetch = draftFetch; requests = []; });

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
    arrayBuffer: async () => new Uint8Array([sizeBytes & 255, numPages]).buffer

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
    return draftFetch(url, opts);
  };

  await portal.submitOrder();
  assert.ok(capturedFormData, 'Order upload request must be sent');
  const payload = JSON.parse(capturedFormData);
  assert.equal(payload.documents[0].options.duplex, 'DUPLEX_LONG_EDGE');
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

test('Aggregate uploads over 50 MB submit immutable references across an ambiguous failure', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);
  const a = makeFakePdfFile('large.pdf', 26_000_000, 1);
  const b = { ...makeFakePdfFile('notes.docx', 26_000_000, 2), type: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document' };
  await portal.handleFiles([a, b]);
  await new Promise(r => setTimeout(r, 40));
  const items = portal.getCartItems();
  assert.deepEqual(items.map(item => item.status), ['ready', 'ready']);
  assert.equal(items[1].totalPages, 2);
  const posts = [];
  let polls = 0;
  global.fetch = async (url, options) => {
    if (url === '/api/drafts/submissions') {
      posts.push({ body: options.body, key: options.headers['Idempotency-Key'] });
      if (posts.length === 1) throw new Error('response lost');
      if (posts.length === 2) return reply({ state: 'PROCESSING', submission_id: 'sub_test' }, 202);
      return reply({ state: 'ACCEPTED', display_code: '0012', order_id: 'ord_test_2', total_price_paise: 123,
        pin_expires_at: new Date(Date.now() + 500000).toISOString() });
    }
    if (url === '/api/drafts/submissions/sub_test') {
      polls++;
      return reply({ state: 'FAILED', error: 'Check the selected pages' });
    }
    return draftFetch(url, options);
  };
  await portal.submitOrder();
  const saved = [...sessionStorage.values.values()].find(value => value.includes(posts[0].key));
  assert.ok(saved, 'ambiguous response must retain key and immutable payload');
  portal.removeDoc(items[0].id);
  assert.equal(portal.getCartItems().length, 2, 'pending order locks the document set');
  const snapshot = [...items];
  portal.setCartItems([]);
  portal.renderCart();
  assert.equal(document.getElementById('btn-review-order').disabled, false, 'pending recovery must work with an empty cart');
  await portal.submitOrder();
  assert.deepEqual(posts[0], posts[1]);
  portal.setCartItems(snapshot);
  portal.renderCart();
  assert.equal(polls, 1);
  assert.match(document.getElementById('cart-alert').textContent, /selected pages/);
  await portal.submitOrder();
  assert.notEqual(posts[1].key, posts[2].key);
  assert.deepEqual(JSON.parse(posts[2].body).documents.map(doc => doc.document_id), snapshot.map(item => item.documentId));
  assert.equal(document.getElementById('checkout-total-amount').textContent, portal.formatRupees(123));
  await startNewOrderAfterStatus();
});

test('Structured submission failure displays specific message, preserves cart/settings, and permits retry', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);
  await portal.handleFiles([makeFakePdfFile('multi.pdf', 1000, 4)]);
  await new Promise(r => setTimeout(r, 40));
  const items = portal.getCartItems();
  assert.equal(items.length, 1);
  assert.equal(items[0].settings.sides, 'Single-sided', 'Single-sided default must remain unchanged');

  const keys = [];
  let subCalls = 0;
  global.fetch = async (url, options) => {
    if (url === '/api/drafts/submissions') {
      keys.push(options.headers['Idempotency-Key']);
      subCalls++;
      if (subCalls === 1) return reply({ state: 'PROCESSING', submission_id: 'sub_struct_1' }, 202);
      if (subCalls === 2) throw new Error('network drop');
      return reply({
        state: 'ACCEPTED',
        display_code: '4455',
        order_id: 'ord_struct_ok',
        total_price_paise: 800,
        pin_expires_at: new Date(Date.now() + 500000).toISOString(),
      });
    }
    if (url === '/api/drafts/submissions/sub_struct_1') {
      return reply({
        state: 'FAILED',
        code: 'INSUFFICIENT_PAPER',
        error: 'Not enough paper is available at this kiosk for this order. Reduce pages or copies, or try another kiosk.',
      });
    }
    return draftFetch(url, options);
  };

  await portal.submitOrder();
  const alertText = document.getElementById('cart-alert').textContent;
  assert.match(alertText, /Not enough paper is available at this kiosk/);
  assert.equal(portal.getCartItems().length, 1, 'Cart contents must survive recoverable rejection');
  assert.equal(portal.getCartItems()[0].settings.sides, 'Single-sided', 'Settings must survive recoverable rejection');

  // Ambiguous transport failure preserves the newly created idempotency key
  await portal.submitOrder();
  assert.notEqual(keys[0], keys[1], 'Definitive recoverable rejection must permit a new submission key');
  await portal.submitOrder();
  assert.equal(keys[1], keys[2], 'Ambiguous transport failure must preserve the active submission key');
  assert.equal(document.getElementById('checkout-total-amount').textContent, portal.formatRupees(800));
  await startNewOrderAfterStatus();
});

test('Upload retry reuses its admission and removal aborts TUS and revokes the document', async () => {
  portal.setCartItems([]);
  failTus = true;
  await portal.handleFiles([makeFakePdfFile('retry.pdf', 100, 1)]);
  await new Promise(r => setTimeout(r, 40));
  const item = portal.getCartItems()[0];
  assert.equal(item.status, 'error');
  const originalID = item.admission.document_id;
  const before = uploadCount;
  portal.retryDoc(item.id);
  await new Promise(r => setTimeout(r, 40));
  assert.equal(item.status, 'ready');
  assert.equal(uploadCount, before + 1);
  assert.equal(item.documentId, originalID);
  heldFile = 'cancel.pdf';
  const started = new Promise(resolve => { startedHeldUpload = resolve; });
  await portal.handleFiles([makeFakePdfFile(heldFile, 100, 1)]);
  await started;
  const held = portal.getCartItems().find(doc => doc.name === heldFile);
  portal.removeDoc(held.id);
  await new Promise(r => setTimeout(r, 20));
  assert.ok(abortedTus);
  assert.ok(requests.some(([method, url]) => method === 'DELETE' && url.endsWith(held.admission.document_id)));
  assert.ok(!portal.getCartItems().includes(held));
  heldFile = '';
  portal.removeDoc(item.id);
});

test('Unavailable draft service and expired draft produce recoverable errors without fallback', async () => {
  portal.setCartItems([]);
  global.fetch = async (url, options) => {
    assert.match(url, /^\/api\/drafts/);
    if (url === '/api/drafts') return { ok: false, status: 404, json: async () => { throw new SyntaxError('not JSON'); } };
    return draftFetch(url, options);
  };
  await portal.handleFiles([makeFakePdfFile('unavailable.pdf', 100, 1)]);
  await new Promise(r => setTimeout(r, 30));
  const item = portal.getCartItems()[0];
  assert.equal(item.status, 'error');
  assert.match(item.errorMessage, /temporarily unavailable/);
  global.fetch = async (url, options) => url === '/api/drafts/documents' ? reply({}, 410) : draftFetch(url, options);
  portal.retryDoc(item.id);
  await new Promise(r => setTimeout(r, 30));
  assert.match(item.errorMessage, /session expired/);
  portal.removeDoc(item.id);
});

test('New submission requires the whole cart to be ready, even on a direct submit call', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);
  await portal.handleFiles([makeFakePdfFile('ready.pdf', 100, 1)]);
  await new Promise(resolve => setTimeout(resolve, 40));
  failTus = true;
  await portal.handleFiles([makeFakePdfFile('failed.pdf', 100, 1)]);
  await new Promise(resolve => setTimeout(resolve, 40));
  const [ready, failed] = portal.getCartItems();
  assert.equal(ready.status, 'ready');
  assert.equal(failed.status, 'error');
  const button = document.getElementById('btn-review-order');
  assert.equal(button.disabled, true);
  button.disabled = false;
  await portal.submitOrder();
  assert.ok(!requests.some(([, url]) => url === '/api/drafts/submissions'));
  assert.match(document.getElementById('cart-alert').textContent, /retry or remove/i);
  portal.removeDoc(failed.id);
  assert.equal(button.disabled, false);
  portal.removeDoc(ready.id);
});

test('An expired draft invalidates the entire cart and requires explicit removal before starting a new draft', async () => {
  resetPricingWithDuplex(true);
  portal.setCartItems([]);
  await portal.handleFiles([makeFakePdfFile('existing.pdf', 100, 1)]);
  await new Promise(resolve => setTimeout(resolve, 40));
  const ready = portal.getCartItems()[0];
  global.fetch = async (url, opts) => url === '/api/drafts/documents' ? reply({}, 410) : draftFetch(url, opts);
  await portal.handleFiles([makeFakePdfFile('expired.pdf', 100, 1)]);
  await new Promise(resolve => setTimeout(resolve, 40));
  assert.deepEqual(portal.getCartItems().map(item => item.status), ['error', 'error']);
  const count = requests.length;
  await portal.handleFiles([makeFakePdfFile('fresh.pdf', 100, 1)]);
  portal.retryDoc(ready.id);
  assert.equal(requests.length, count);
  assert.equal(portal.getCartItems().length, 2);
  for (const item of [...portal.getCartItems()]) portal.removeDoc(item.id);
  global.fetch = draftFetch;
  requests.length = 0;
  await portal.handleFiles([makeFakePdfFile('fresh.pdf', 100, 1)]);
  await new Promise(resolve => setTimeout(resolve, 40));
  assert.equal(portal.getCartItems()[0].status, 'ready');
  assert.ok(requests.some(([method, url]) => method === 'POST' && url === '/api/drafts'));
});
