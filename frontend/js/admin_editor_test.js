const test = require('node:test');
const assert = require('node:assert/strict');
const { createAdEditorState, executeAdArtworkUpload, createOrdersRequestFence } = require('./admin.js');

test('Admin Ad Editor — preserves sort_order when editing an existing advertisement', () => {
  const editor = createAdEditorState();
  editor.openEdit({
    id: 'ad-existing-7',
    title: 'Monsoon Banner',
    mobile_image_url: '/api/ads/images/0123456789abcdef0123456789abcdef.png',
    kiosk_image_url: '/api/ads/images/fedcba9876543210fedcba9876543210.jpg',
    link_url: 'https://example.com',
    sort_order: 4,
    is_active: true
  });

  assert.equal(editor.getSortOrder(), 4);
  const payload = editor.buildSavePayload({
    title: 'Monsoon Banner Updated',
    mobile_image_url: '/api/ads/images/0123456789abcdef0123456789abcdef.png',
    kiosk_image_url: '/api/ads/images/fedcba9876543210fedcba9876543210.jpg',
    link_url: 'https://example.com',
    is_active: true
  });

  assert.equal(payload.id, 'ad-existing-7');
  assert.equal(payload.sort_order, 4);
});

test('Admin Ad Editor — executeAdArtworkUpload handles HTTP, JSON parse, and network errors for current editor', async () => {
  const editor = createAdEditorState();
  editor.openCreate();

  const errors = [];
  // 1. HTTP error (non-ok response)
  await executeAdArtworkUpload({
    editorState: editor,
    uploadFn: async () => ({ ok: false, text: async () => JSON.stringify({ error: 'unsupported image' }) }),
    onError: (err) => errors.push(err.message)
  });
  assert.equal(errors[0], 'unsupported image');
  assert.equal(editor.canSave(), true);

  // 2. JSON parse error
  await executeAdArtworkUpload({
    editorState: editor,
    uploadFn: async () => ({ ok: true, text: async () => '{bad-json' }),
    onError: (err) => errors.push(err.message)
  });
  assert.equal(errors.length, 2);
  assert.equal(editor.canSave(), true);

  // 3. Network error
  await executeAdArtworkUpload({
    editorState: editor,
    uploadFn: async () => { throw new Error('network down'); },
    onError: (err) => errors.push(err.message)
  });
  assert.equal(errors[2], 'network down');
  assert.equal(editor.canSave(), true);
});

test('Admin Ad Editor — executeAdArtworkUpload ignores stale responses and errors after closing or switching editor', async () => {
  const editor = createAdEditorState();
  editor.openEdit({ id: 'ad-A', sort_order: 2 });

  let resolveUploadA;
  const successes = [];
  const errors = [];

  const uploadA = executeAdArtworkUpload({
    editorState: editor,
    uploadFn: () => new Promise((resolve) => { resolveUploadA = resolve; }),
    onSuccess: (data) => successes.push(data),
    onError: (err) => errors.push(err.message)
  });
  assert.equal(editor.canSave(), false);

  // Switch to ad-B before uploadA finishes.
  editor.openEdit({ id: 'ad-B', sort_order: 5 });
  assert.equal(editor.canSave(), true);

  resolveUploadA({ ok: true, text: async () => JSON.stringify({ image_url: '/api/ads/images/stale.png' }) });
  const resA = await uploadA;
  assert.equal(resA.stale, true);
  assert.equal(successes.length, 0);
  assert.equal(errors.length, 0);
  assert.equal(editor.getSortOrder(), 5);

  // Stale error in closed modal must also be ignored.
  let rejectUploadB;
  const uploadB = executeAdArtworkUpload({
    editorState: editor,
    uploadFn: () => new Promise((_, reject) => { rejectUploadB = reject; }),
    onError: (err) => errors.push(err.message)
  });
  editor.close();
  rejectUploadB(new Error('late network error'));
  const resB = await uploadB;
  assert.equal(resB.stale, true);
  assert.equal(errors.length, 0);
});

test('Admin Ad Editor — concurrent uploads where first fails keeps saving blocked while second is pending', async () => {
  const editor = createAdEditorState();
  editor.openCreate();

  let resolveSecond;
  const errors = [];
  const successes = [];
  const states = [];

  const firstPromise = executeAdArtworkUpload({
    editorState: editor,
    uploadFn: async () => ({ ok: false, text: async () => JSON.stringify({ error: 'first failed' }) }),
    onError: (err) => errors.push(err.message),
    onStateChange: () => states.push(editor.canSave())
  });

  const secondPromise = executeAdArtworkUpload({
    editorState: editor,
    uploadFn: () => new Promise((resolve) => { resolveSecond = resolve; }),
    onSuccess: (data) => successes.push(data.image_url),
    onStateChange: () => states.push(editor.canSave())
  });

  await firstPromise;
  assert.equal(errors.length, 1);
  assert.equal(errors[0], 'first failed');
  assert.equal(editor.canSave(), false, 'saving must remain blocked while second upload is still pending');

  resolveSecond({ ok: true, text: async () => JSON.stringify({ image_url: '/api/ads/images/0123456789abcdef0123456789abcdef.png' }) });
  await secondPromise;
  assert.equal(successes.length, 1);
  assert.equal(editor.canSave(), true);
});

test('Admin order search debounce, filters and pagination suppress older responses and errors', async () => {
  const fence = createOrdersRequestFence();
  const rendered = [];
  const errors = [];
  const requests = [];
  const read = () => new Promise((resolve, reject) => requests.push({ resolve, reject }));
  const load = () => fence.load(read, value => rendered.push(value), error => errors.push(error.message));
  const originalQuery = load();
  fence.invalidate(); // Search text changed before its debounce fires.
  requests[0].resolve('previous search');
  await originalQuery;
  assert.deepEqual(rendered, []);
  const filtered = load();
  const pageTwo = load();
  requests[2].resolve('filtered page two');
  await pageTwo;
  requests[1].reject(new Error('old filter failed'));
  await filtered;
  assert.deepEqual(rendered, ['filtered page two']);
  assert.deepEqual(errors, []);
});
