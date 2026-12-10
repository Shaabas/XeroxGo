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

let customGetDocument = null;
global.window = {
  __PORTAL_TEST__: true,
  location: { pathname: '/k/kiosk-test', search: '', hostname: 'localhost' },
  scrollTo: () => {},
  addEventListener: () => {},
  document: global.document,
  pdfjsLib: {
    getDocument: (opts) => {
      if (customGetDocument) return customGetDocument(opts);
      return {
        promise: Promise.resolve({
          numPages: Number(new URL(opts.url).searchParams.get('pages')),
          destroy: async () => {},
          getPage: async () => ({
            getViewport: () => ({ width: 595, height: 842 }),
            render: () => ({ promise: Promise.resolve(), cancel: () => {} })
          })
        }),
        destroy: async () => {}
      };
    }
  }
};

global.sessionStorage = {
  values: new Map(),
  setItem(key, value) { this.values.set(key, value); },
  getItem(key) { return this.values.get(key) || null; },
  removeItem(key) { this.values.delete(key); }
};
global.localStorage = global.sessionStorage;
global.crypto = require('node:crypto').webcrypto;

const reply = (body, status = 200, headers = {}) => ({
  ok: status < 400,
  status,
  headers: {
    get: (name) => headers[name] ?? headers[name.toLowerCase()] ?? null
  },
  json: async () => body,
  text: async () => JSON.stringify(body)
});

function createDeferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function flushMicrotasks(ticks = 6) {
  for (let i = 0; i < ticks; i++) {
    await new Promise(r => setImmediate(r));
  }
}

function makeFakeFile(name, size = 1024, pages = 2, type = 'application/pdf') {
  return {
    name,
    size,
    pages,
    type,
    arrayBuffer: async () => new ArrayBuffer(8)
  };
}

global.fetch = async () => reply({}, 404);
require('./portal.js');
const portal = window.__portal;

function resetPricing() {
  portal.setPricingConfig({
    bw_simplex_price_paise: 300,
    bw_duplex_price_paise: 500,
    color_simplex_price_paise: 800,
    color_duplex_price_paise: 1000,
    color_enabled: true,
    duplex_enabled: true,
    duplex_supported: true
  });
}

test.beforeEach(async () => {
  customGetDocument = null;
  resetPricing();
  // Clear any leftover cart items cleanly
  const existing = portal.getCartItems().slice();
  for (const it of existing) {
    portal.removeDoc(it.id);
  }
  await flushMicrotasks();
});

test('1 & 4. Four selected documents start exactly two concurrent uploads and active uploads never exceed two', async () => {
  const admitted = new Map();
  const uploadBarriers = new Map();
  let activeUploads = 0;
  let maxActiveUploads = 0;
  const startedOrder = [];

  global.fetch = async (url, options = {}) => {
    if (url === '/api/drafts') return reply({ draft_id: 'draft-1' }, 201);
    if (url === '/api/drafts/documents') {
      const data = JSON.parse(options.body);
      admitted.set(data.document_id, { state: 'UPLOADING', upload_active: false });
      return reply({ upload_token: data.document_id, filename: data.filename }, 201);
    }
    if (url === 'https://uploads.example/api/document-upload') {
      const id = options.headers.Authorization.slice(7);
      const file = options.body;
      activeUploads++;
      if (activeUploads > maxActiveUploads) maxActiveUploads = activeUploads;
      startedOrder.push(file.name);
      const d = createDeferred();
      uploadBarriers.set(file.name, { d, id, file });
      try {
        await d.promise;
        admitted.set(id, {
          state: 'VERIFIED_SOURCE',
          page_count: file.pages,
          source_size_bytes: file.size,
          source_pdf_url: 'https://storage.example/signed?pages=' + file.pages,
          source_pdf_expires_at: new Date(Date.now() + 900000).toISOString()
        });
        return reply({}, 202);
      } finally {
        activeUploads--;
      }
    }
    const docId = /^\/api\/drafts\/documents\/(doc_[a-f0-9]+)$/.exec(url)?.[1];
    if (docId) {
      if (options.method === 'DELETE') { admitted.delete(docId); return reply({}); }
      return admitted.has(docId) ? reply(admitted.get(docId)) : reply({}, 404);
    }
    return reply({}, 404);
  };

  await portal.handleFiles([
    makeFakeFile('doc1.pdf'),
    makeFakeFile('doc2.pdf'),
    makeFakeFile('doc3.pdf'),
    makeFakeFile('doc4.pdf')
  ]);
  await flushMicrotasks();

  assert.deepEqual(startedOrder, ['doc1.pdf', 'doc2.pdf']);
  assert.equal(activeUploads, 2);
  assert.equal(maxActiveUploads, 2);
  assert.equal(portal.getCartItems()[2].statusText, 'Waiting to upload…');
  assert.equal(portal.getCartItems()[3].statusText, 'Waiting to upload…');

  // Complete doc1 -> doc3 starts
  uploadBarriers.get('doc1.pdf').d.resolve();
  await flushMicrotasks();
  assert.deepEqual(startedOrder, ['doc1.pdf', 'doc2.pdf', 'doc3.pdf']);
  assert.equal(activeUploads, 2);
  assert.equal(maxActiveUploads, 2);

  // Complete doc2 -> doc4 starts
  uploadBarriers.get('doc2.pdf').d.resolve();
  await flushMicrotasks();
  assert.deepEqual(startedOrder, ['doc1.pdf', 'doc2.pdf', 'doc3.pdf', 'doc4.pdf']);
  assert.equal(activeUploads, 2);

  // Complete doc3 and doc4
  uploadBarriers.get('doc3.pdf').d.resolve();
  uploadBarriers.get('doc4.pdf').d.resolve();
  await Promise.all(portal.getCartItems().map(it => it.ingestion));

  assert.equal(maxActiveUploads, 2);
  assert.deepEqual(portal.getCartItems().map(it => it.name), ['doc1.pdf', 'doc2.pdf', 'doc3.pdf', 'doc4.pdf']);
  assert.deepEqual(portal.getCartItems().map(it => it.status), ['ready', 'ready', 'ready', 'ready']);
});

test('2 & 3. Third document uploads while earlier document is preparing PDF, and slow PDF.js loading does not block uploads', async () => {
  const admitted = new Map();
  const uploadBarriers = new Map();
  const pdfBarriers = new Map();
  const startedUploads = [];

  customGetDocument = ({ url }) => {
    const name = new URL(url).searchParams.get('name');
    const d = createDeferred();
    pdfBarriers.set(name, d);
    return {
      promise: d.promise.then(() => ({
        numPages: 2,
        destroy: async () => {},
        getPage: async () => ({
          getViewport: () => ({ width: 595, height: 842 }),
          render: () => ({ promise: Promise.resolve(), cancel: () => {} })
        })
      })),
      destroy: async () => {}
    };
  };

  global.fetch = async (url, options = {}) => {
    if (url === '/api/drafts') return reply({ draft_id: 'draft-2' }, 201);
    if (url === '/api/drafts/documents') {
      const data = JSON.parse(options.body);
      admitted.set(data.document_id, { state: 'UPLOADING', upload_active: false });
      return reply({ upload_token: data.document_id }, 201);
    }
    if (url === 'https://uploads.example/api/document-upload') {
      const id = options.headers.Authorization.slice(7);
      const file = options.body;
      startedUploads.push(file.name);
      const d = createDeferred();
      uploadBarriers.set(file.name, { d, id, file });
      options.signal?.addEventListener('abort', () => d.reject(new DOMException('Aborted', 'AbortError')), { once: true });
      await d.promise;
      // doc1 enters VERIFYING (slow backend conversion); doc2/doc3 go to VERIFIED_SOURCE (slow PDF.js)
      if (file.name === 'doc1.docx') {
        admitted.set(id, { state: 'VERIFYING' });
      } else {
        admitted.set(id, {
          state: 'VERIFIED_SOURCE',
          page_count: 2,
          source_size_bytes: file.size,
          source_pdf_url: 'https://storage.example/signed?name=' + encodeURIComponent(file.name),
          source_pdf_expires_at: new Date(Date.now() + 900000).toISOString()
        });
      }
      return reply({}, 202);
    }
    const docId = /^\/api\/drafts\/documents\/(doc_[a-f0-9]+)$/.exec(url)?.[1];
    if (docId) {
      if (options.method === 'DELETE') { admitted.delete(docId); return reply({}); }
      return admitted.has(docId) ? reply(admitted.get(docId)) : reply({}, 404);
    }
    return reply({}, 404);
  };

  await portal.handleFiles([
    makeFakeFile('doc1.docx', 1024, 2, 'application/vnd.openxmlformats-officedocument.wordprocessingml.document'),
    makeFakeFile('doc2.pdf'),
    makeFakeFile('doc3.pdf'),
    makeFakeFile('doc4.pdf')
  ]);
  await flushMicrotasks();
  assert.deepEqual(startedUploads, ['doc1.docx', 'doc2.pdf']);

  // Finish doc1 upload -> doc1 is now in Stage B (VERIFYING / Preparing PDF…), so doc3 MUST start uploading immediately!
  uploadBarriers.get('doc1.docx').d.resolve();
  await flushMicrotasks();
  assert.equal(portal.getCartItems()[0].statusText, 'Preparing PDF…');
  assert.deepEqual(startedUploads, ['doc1.docx', 'doc2.pdf', 'doc3.pdf']);

  // Finish doc2 upload -> doc2 is now blocked on slow PDF.js loadDocumentPDF, so doc4 MUST start uploading immediately!
  uploadBarriers.get('doc2.pdf').d.resolve();
  await flushMicrotasks();
  assert.ok(pdfBarriers.has('doc2.pdf'));
  assert.deepEqual(startedUploads, ['doc1.docx', 'doc2.pdf', 'doc3.pdf', 'doc4.pdf']);

  // Finish doc3 and doc4 uploads while doc1 is still VERIFYING and doc2 is still loading PDF.js
  uploadBarriers.get('doc3.pdf').d.resolve();
  uploadBarriers.get('doc4.pdf').d.resolve();
  await flushMicrotasks();

  // Now complete doc1 backend conversion and all PDF.js loads
  const doc1Id = uploadBarriers.get('doc1.docx').id;
  admitted.set(doc1Id, {
    state: 'VERIFIED_SOURCE',
    page_count: 2,
    source_size_bytes: 1024,
    source_pdf_url: 'https://storage.example/signed?name=doc1.docx',
    source_pdf_expires_at: new Date(Date.now() + 900000).toISOString()
  });

  // Resolve PDF.js barriers as they appear
  for (const name of ['doc2.pdf', 'doc3.pdf', 'doc4.pdf']) {
    pdfBarriers.get(name).resolve();
  }
  // Wait for doc1's 1s poll to observe VERIFIED_SOURCE and trigger pdfBarriers
  await new Promise(r => setTimeout(r, 1100));
  pdfBarriers.get('doc1.docx').resolve();

  await Promise.all(portal.getCartItems().map(it => it.ingestion));
  assert.deepEqual(portal.getCartItems().map(it => it.status), ['ready', 'ready', 'ready', 'ready']);
});

test('5. Lost successful upload responses do not cause duplicate transfers', async () => {
  const admitted = new Map();
  let uploadCalls = 0;

  global.fetch = async (url, options = {}) => {
    if (url === '/api/drafts') return reply({ draft_id: 'draft-5' }, 201);
    if (url === '/api/drafts/documents') {
      const data = JSON.parse(options.body);
      admitted.set(data.document_id, { state: 'UPLOADING', upload_active: false });
      return reply({ upload_token: data.document_id }, 201);
    }
    if (url === 'https://uploads.example/api/document-upload') {
      uploadCalls++;
      const id = options.headers.Authorization.slice(7);
      const file = options.body;
      // Server actually received and processed the upload, but the HTTP response is lost!
      admitted.set(id, {
        state: 'VERIFIED_SOURCE',
        page_count: file.pages,
        source_size_bytes: file.size,
        source_pdf_url: 'https://storage.example/signed?pages=' + file.pages,
        source_pdf_expires_at: new Date(Date.now() + 900000).toISOString()
      });
      throw new Error('network connection reset');
    }
    const docId = /^\/api\/drafts\/documents\/(doc_[a-f0-9]+)$/.exec(url)?.[1];
    if (docId) {
      if (options.method === 'DELETE') { admitted.delete(docId); return reply({}); }
      return admitted.has(docId) ? reply(admitted.get(docId)) : reply({}, 404);
    }
    return reply({}, 404);
  };

  await portal.handleFiles([makeFakeFile('lost.pdf')]);
  await Promise.all(portal.getCartItems().map(it => it.ingestion));

  assert.equal(uploadCalls, 1);
  assert.equal(portal.getCartItems()[0].status, 'ready');
});

test('6. HTTP 429 retries preserve the existing grant', async () => {
  const admitted = new Map();
  let grantCalls = 0;
  const usedTokens = [];

  global.fetch = async (url, options = {}) => {
    if (url === '/api/drafts') return reply({ draft_id: 'draft-6' }, 201);
    if (url === '/api/drafts/documents') {
      grantCalls++;
      const data = JSON.parse(options.body);
      admitted.set(data.document_id, { state: 'UPLOADING', upload_active: false });
      return reply({ upload_token: 'grant-token-' + grantCalls }, 201);
    }
    if (url === 'https://uploads.example/api/document-upload') {
      usedTokens.push(options.headers.Authorization);
      if (usedTokens.length === 1) {
        return reply({ error: 'busy' }, 429, { 'Retry-After': '1' });
      }
      const docId = [...admitted.keys()][0];
      admitted.set(docId, {
        state: 'VERIFIED_SOURCE',
        page_count: 1,
        source_size_bytes: 1024,
        source_pdf_url: 'https://storage.example/signed?pages=1',
        source_pdf_expires_at: new Date(Date.now() + 900000).toISOString()
      });
      return reply({}, 202);
    }
    const docId = /^\/api\/drafts\/documents\/(doc_[a-f0-9]+)$/.exec(url)?.[1];
    if (docId) {
      if (options.method === 'DELETE') { admitted.delete(docId); return reply({}); }
      return admitted.has(docId) ? reply(admitted.get(docId)) : reply({}, 404);
    }
    return reply({}, 404);
  };

  await portal.handleFiles([makeFakeFile('busy.pdf', 1024, 1)]);
  await Promise.all(portal.getCartItems().map(it => it.ingestion));

  assert.equal(grantCalls, 1);
  assert.deepEqual(usedTokens, ['Bearer grant-token-1', 'Bearer grant-token-1']);
  assert.equal(portal.getCartItems()[0].status, 'ready');
});

test('7. Removing queued or active documents releases resources and upload slots correctly', async () => {
  const admitted = new Map();
  const uploadBarriers = new Map();
  const abortedUploads = [];
  const startedUploads = [];

  global.fetch = async (url, options = {}) => {
    if (url === '/api/drafts') return reply({ draft_id: 'draft-7' }, 201);
    if (url === '/api/drafts/documents') {
      const data = JSON.parse(options.body);
      admitted.set(data.document_id, { state: 'UPLOADING', upload_active: false });
      return reply({ upload_token: data.document_id }, 201);
    }
    if (url === 'https://uploads.example/api/document-upload') {
      const id = options.headers.Authorization.slice(7);
      const file = options.body;
      startedUploads.push(file.name);
      const d = createDeferred();
      uploadBarriers.set(file.name, { d, id, file });
      options.signal?.addEventListener('abort', () => {
        abortedUploads.push(file.name);
        d.reject(new DOMException('Aborted', 'AbortError'));
      }, { once: true });
      await d.promise;
      admitted.set(id, {
        state: 'VERIFIED_SOURCE',
        page_count: file.pages,
        source_size_bytes: file.size,
        source_pdf_url: 'https://storage.example/signed?pages=' + file.pages,
        source_pdf_expires_at: new Date(Date.now() + 900000).toISOString()
      });
      return reply({}, 202);
    }
    const docId = /^\/api\/drafts\/documents\/(doc_[a-f0-9]+)$/.exec(url)?.[1];
    if (docId) {
      if (options.method === 'DELETE') { admitted.delete(docId); return reply({}); }
      return admitted.has(docId) ? reply(admitted.get(docId)) : reply({}, 404);
    }
    return reply({}, 404);
  };

  await portal.handleFiles([
    makeFakeFile('active1.pdf'),
    makeFakeFile('active2.pdf'),
    makeFakeFile('queued3.pdf'),
    makeFakeFile('queued4.pdf')
  ]);
  await flushMicrotasks();
  assert.deepEqual(startedUploads, ['active1.pdf', 'active2.pdf']);

  const [item1, item2, item3, item4] = portal.getCartItems();

  // Remove queued3 while still waiting in queue -> never starts uploading
  portal.removeDoc(item3.id);
  // Remove active1 while uploading -> aborts upload and immediately frees slot for queued4!
  portal.removeDoc(item1.id);
  await flushMicrotasks();

  assert.deepEqual(abortedUploads, ['active1.pdf']);
  assert.deepEqual(startedUploads, ['active1.pdf', 'active2.pdf', 'queued4.pdf']);

  // Complete active2 and queued4
  uploadBarriers.get('active2.pdf').d.resolve();
  uploadBarriers.get('queued4.pdf').d.resolve();
  await Promise.all([item2.ingestion, item4.ingestion]);

  assert.deepEqual(portal.getCartItems().map(it => it.name), ['active2.pdf', 'queued4.pdf']);
  assert.deepEqual(portal.getCartItems().map(it => it.status), ['ready', 'ready']);
});

test('8. Removing all documents and immediately adding another does not create draft ownership races', async () => {
  const admitted = new Map();
  const events = [];
  let draftSeq = 0;
  const deleteBarrier = createDeferred();

  global.fetch = async (url, options = {}) => {
    if (url === '/api/drafts') {
      draftSeq++;
      const draftId = 'draft-' + draftSeq;
      events.push('POST /api/drafts -> ' + draftId);
      return reply({ draft_id: draftId }, 201);
    }
    if (url === '/api/drafts/documents') {
      const data = JSON.parse(options.body);
      events.push('POST /api/drafts/documents ' + data.filename);
      admitted.set(data.document_id, { state: 'UPLOADING', upload_active: false });
      return reply({ upload_token: data.document_id }, 201);
    }
    if (url === 'https://uploads.example/api/document-upload') {
      const id = options.headers.Authorization.slice(7);
      const file = options.body;
      admitted.set(id, {
        state: 'VERIFIED_SOURCE',
        page_count: file.pages,
        source_size_bytes: file.size,
        source_pdf_url: 'https://storage.example/signed?pages=' + file.pages,
        source_pdf_expires_at: new Date(Date.now() + 900000).toISOString()
      });
      return reply({}, 202);
    }
    const docId = /^\/api\/drafts\/documents\/(doc_[a-f0-9]+)$/.exec(url)?.[1];
    if (docId) {
      if (options.method === 'DELETE') {
        events.push('DELETE start ' + docId);
        await deleteBarrier.promise;
        admitted.delete(docId);
        events.push('DELETE end ' + docId);
        return reply({});
      }
      return admitted.has(docId) ? reply(admitted.get(docId)) : reply({}, 404);
    }
    return reply({}, 404);
  };

  await portal.handleFiles([makeFakeFile('first.pdf')]);
  await Promise.all(portal.getCartItems().map(it => it.ingestion));
  const firstId = portal.getCartItems()[0].id;

  // Remove the entire cart and IMMEDIATELY add two new documents
  portal.removeDoc(firstId);
  await portal.handleFiles([makeFakeFile('second-a.pdf'), makeFakeFile('second-b.pdf')]);
  await flushMicrotasks();

  // New draft must NOT be created until the old document's DELETE finishes
  assert.equal(draftSeq, 1);

  deleteBarrier.resolve();
  await Promise.all(portal.getCartItems().map(it => it.ingestion));

  // Exactly one new draft was created for both new documents, AFTER DELETE completed
  assert.equal(draftSeq, 2);
  const deleteEndIdx = events.indexOf('DELETE end ' + firstId);
  const secondDraftIdx = events.indexOf('POST /api/drafts -> draft-2');
  assert.ok(deleteEndIdx !== -1 && secondDraftIdx > deleteEndIdx);
  assert.deepEqual(portal.getCartItems().map(it => it.status), ['ready', 'ready']);
});

test('9. Failed documents can be retried without duplicate scheduling', async () => {
  const admitted = new Map();
  let uploadAttempts = 0;

  global.fetch = async (url, options = {}) => {
    if (url === '/api/drafts') return reply({ draft_id: 'draft-9' }, 201);
    if (url === '/api/drafts/documents') {
      const data = JSON.parse(options.body);
      admitted.set(data.document_id, { state: 'UPLOADING', upload_active: false });
      return reply({ upload_token: data.document_id }, 201);
    }
    if (url === 'https://uploads.example/api/document-upload') {
      uploadAttempts++;
      const id = options.headers.Authorization.slice(7);
      const file = options.body;
      if (uploadAttempts <= 2) {
        throw new Error('Temporary upload failure');
      } else {
        admitted.set(id, {
          state: 'VERIFIED_SOURCE',
          page_count: file.pages,
          source_size_bytes: file.size,
          source_pdf_url: 'https://storage.example/signed?pages=' + file.pages,
          source_pdf_expires_at: new Date(Date.now() + 900000).toISOString()
        });
      }
      return reply({}, 202);
    }
    const docId = /^\/api\/drafts\/documents\/(doc_[a-f0-9]+)$/.exec(url)?.[1];
    if (docId) {
      if (options.method === 'DELETE') { admitted.delete(docId); return reply({}); }
      return admitted.has(docId) ? reply(admitted.get(docId)) : reply({}, 404);
    }
    return reply({}, 404);
  };

  await portal.handleFiles([makeFakeFile('flaky.pdf')]);
  await Promise.all(portal.getCartItems().map(it => it.ingestion));

  const item = portal.getCartItems()[0];
  assert.equal(item.status, 'error');
  assert.equal(uploadAttempts, 2);

  // Trigger retryDoc twice in rapid succession -> only one retry run should execute
  portal.retryDoc(item.id);
  portal.retryDoc(item.id);
  await item.ingestion;

  assert.equal(uploadAttempts, 3);
  assert.equal(item.status, 'ready');
});

test('10. Place Order remains disabled until every remaining document is ready', async () => {
  const admitted = new Map();
  const uploadBarriers = new Map();
  const btnPlaceOrder = document.getElementById('btn-review-order');

  global.fetch = async (url, options = {}) => {
    if (url === '/api/drafts') return reply({ draft_id: 'draft-10' }, 201);
    if (url === '/api/drafts/documents') {
      const data = JSON.parse(options.body);
      admitted.set(data.document_id, { state: 'UPLOADING', upload_active: false });
      return reply({ upload_token: data.document_id }, 201);
    }
    if (url === 'https://uploads.example/api/document-upload') {
      const id = options.headers.Authorization.slice(7);
      const file = options.body;
      const d = createDeferred();
      uploadBarriers.set(file.name, { d, id, file });
      options.signal?.addEventListener('abort', () => d.reject(new DOMException('Aborted', 'AbortError')), { once: true });
      await d.promise;
      admitted.set(id, {
        state: 'VERIFIED_SOURCE',
        page_count: file.pages,
        source_size_bytes: file.size,
        source_pdf_url: 'https://storage.example/signed?pages=' + file.pages,
        source_pdf_expires_at: new Date(Date.now() + 900000).toISOString()
      });
      return reply({}, 202);
    }
    const docId = /^\/api\/drafts\/documents\/(doc_[a-f0-9]+)$/.exec(url)?.[1];
    if (docId) {
      if (options.method === 'DELETE') { admitted.delete(docId); return reply({}); }
      return admitted.has(docId) ? reply(admitted.get(docId)) : reply({}, 404);
    }
    return reply({}, 404);
  };

  await portal.handleFiles([
    makeFakeFile('a.pdf'),
    makeFakeFile('b.pdf'),
    makeFakeFile('c.pdf')
  ]);
  await flushMicrotasks();
  assert.equal(btnPlaceOrder.disabled, true);

  // Only a.pdf finishes -> b.pdf and c.pdf still pending -> still disabled
  uploadBarriers.get('a.pdf').d.resolve();
  await portal.getCartItems()[0].ingestion;
  assert.equal(portal.getCartItems()[0].status, 'ready');
  assert.equal(btnPlaceOrder.disabled, true);

  // Remove b.pdf while c.pdf is still uploading -> still disabled
  portal.removeDoc(portal.getCartItems()[1].id);
  assert.equal(btnPlaceOrder.disabled, true);

  // Complete c.pdf -> all remaining documents are ready -> Place Order enabled!
  uploadBarriers.get('c.pdf').d.resolve();
  await portal.getCartItems()[1].ingestion;
  assert.equal(btnPlaceOrder.disabled, false);
});

test('11. Queued document does not exhaust 15-minute processing allowance while waiting for an upload slot', async () => {
  const origDateNow = Date.now;
  let now = 1_700_000_000_000;
  Date.now = () => now;

  try {
    const admitted = new Map();
    const uploadBarriers = new Map();

    global.fetch = async (url, options = {}) => {
      if (url === '/api/drafts') return reply({ draft_id: 'draft-11' }, 201);
      if (url === '/api/drafts/documents') {
        const data = JSON.parse(options.body);
        admitted.set(data.document_id, { state: 'UPLOADING', upload_active: false });
        return reply({ upload_token: data.document_id }, 201);
      }
      if (url === 'https://uploads.example/api/document-upload') {
        const id = options.headers.Authorization.slice(7);
        const file = options.body;
        const d = createDeferred();
        uploadBarriers.set(file.name, { d, id, file });
        await d.promise;
        if (file.name === 'q3.pdf') {
          admitted.set(id, { state: 'VERIFYING' });
        } else {
          admitted.set(id, {
            state: 'VERIFIED_SOURCE',
            page_count: file.pages,
            source_size_bytes: file.size,
            source_pdf_url: 'https://storage.example/signed?pages=' + file.pages,
            source_pdf_expires_at: new Date(now + 900000).toISOString()
          });
        }
        return reply({}, 202);
      }
      const docId = /^\/api\/drafts\/documents\/(doc_[a-f0-9]+)$/.exec(url)?.[1];
      if (docId) {
        if (options.method === 'DELETE') { admitted.delete(docId); return reply({}); }
        return admitted.has(docId) ? reply(admitted.get(docId)) : reply({}, 404);
      }
      return reply({}, 404);
    };

    await portal.handleFiles([
      makeFakeFile('q1.pdf'),
      makeFakeFile('q2.pdf'),
      makeFakeFile('q3.pdf')
    ]);
    await flushMicrotasks();

    assert.ok(uploadBarriers.has('q1.pdf'));
    assert.ok(uploadBarriers.has('q2.pdf'));
    assert.equal(uploadBarriers.has('q3.pdf'), false);

    // Simulate 16 minutes spent waiting in the FIFO queue before q3 acquires a slot
    now += 16 * 60 * 1000;

    // Release q1 so q3 acquires an upload slot
    uploadBarriers.get('q1.pdf').d.resolve();
    await flushMicrotasks();
    assert.ok(uploadBarriers.has('q3.pdf'));

    // Advance 14 minutes into q3's own 15-minute allowance (still within 15m of slot acquisition,
    // even though 30m have elapsed since handleFiles) and finish q3 upload into VERIFYING
    now += 14 * 60 * 1000;
    uploadBarriers.get('q3.pdf').d.resolve();
    await flushMicrotasks();
    assert.equal(portal.getCartItems()[2].statusText, 'Preparing PDF…');

    // Transition q3 to VERIFIED_SOURCE during Stage B polling
    const q3Id = uploadBarriers.get('q3.pdf').id;
    admitted.set(q3Id, {
      state: 'VERIFIED_SOURCE',
      page_count: 2,
      source_size_bytes: 1024,
      source_pdf_url: 'https://storage.example/signed?pages=2',
      source_pdf_expires_at: new Date(now + 900000).toISOString()
    });

    uploadBarriers.get('q2.pdf').d.resolve();
    await Promise.all(portal.getCartItems().map(it => it.ingestion));

    const q3Item = portal.getCartItems().find(it => it.name === 'q3.pdf');
    assert.equal(q3Item.status, 'ready');
    // q1 and q2 each spent > 15m after acquiring their own slots, so they timed out
    assert.equal(portal.getCartItems()[0].status, 'error');
    assert.equal(portal.getCartItems()[1].status, 'error');
  } finally {
    Date.now = origDateNow;
  }
});
