const test = require('node:test');
const assert = require('node:assert/strict');
const { createAdEditorState } = require('./admin.js');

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

test('Admin Ad Editor — blocks saving while artwork uploads are in flight', () => {
  const editor = createAdEditorState();
  editor.openCreate();
  assert.equal(editor.canSave(), true);

  const t1 = editor.beginUpload();
  const t2 = editor.beginUpload();
  assert.equal(editor.canSave(), false);

  const r1 = editor.finishUpload(t1);
  assert.equal(r1.stale, false);
  assert.equal(editor.canSave(), false, 'must remain blocked until second upload finishes');

  const r2 = editor.finishUpload(t2);
  assert.equal(r2.stale, false);
  assert.equal(editor.canSave(), true);
});

test('Admin Ad Editor — delayed upload responses cannot mutate closed or different editor', () => {
  const editor = createAdEditorState();

  // Start upload in ad-A editor, then close modal before upload completes.
  editor.openEdit({ id: 'ad-A', sort_order: 2 });
  const tokenA = editor.beginUpload();
  assert.equal(editor.canSave(), false);

  editor.close();
  assert.equal(editor.canSave(), true);
  assert.equal(editor.finishUpload(tokenA).stale, true, 'upload from closed modal must be marked stale');

  // Start upload in ad-B editor, switch to ad-C before ad-B upload finishes.
  editor.openEdit({ id: 'ad-B', sort_order: 3 });
  const tokenB = editor.beginUpload();
  editor.openEdit({ id: 'ad-C', sort_order: 5 });
  assert.equal(editor.canSave(), true, 'new editor must not be blocked by previous editor upload');

  const resB = editor.finishUpload(tokenB);
  assert.equal(resB.stale, true, 'delayed upload from ad-B must be ignored in ad-C');
  assert.equal(editor.getSortOrder(), 5);
});

test('Admin Ad Editor — concurrent uploads where first fails once keeps saving blocked while second is pending', () => {
  const editor = createAdEditorState();
  editor.openCreate();

  // Simulate wireArtworkUpload once-only completion guard for two concurrent uploads.
  const runOnceGuard = (token) => {
    let finished = false;
    return () => {
      if (finished) return { stale: true };
      finished = true;
      return editor.finishUpload(token);
    };
  };

  const finishFirst = runOnceGuard(editor.beginUpload());
  const finishSecond = runOnceGuard(editor.beginUpload());
  assert.equal(editor.canSave(), false);

  // First upload fails (HTTP error / JSON parse error / network error) and invokes completion in try/catch/finally.
  const firstRes = finishFirst();
  assert.equal(firstRes.stale, false);
  assert.equal(firstRes.inFlight, 1);
  // Repeated cleanup call in finally must be a no-op so it cannot unlock the second pending upload.
  assert.equal(finishFirst().stale, true);
  assert.equal(editor.canSave(), false, 'saving must remain blocked while second upload is still pending');

  const secondRes = finishSecond();
  assert.equal(secondRes.stale, false);
  assert.equal(secondRes.inFlight, 0);
  assert.equal(editor.canSave(), true);
});
