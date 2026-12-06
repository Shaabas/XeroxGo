const test = require('node:test');
const assert = require('node:assert/strict');
const {
  isValidMobileAdImagePath,
  parseSafeAdLinkUrl,
  createBannerController
} = require('./portal.js');

function createMockClassList(initial = []) {
  const set = new Set(initial);
  return {
    add: (cls) => set.add(cls),
    remove: (cls) => set.delete(cls),
    toggle: (cls, force) => {
      if (force === undefined) {
        if (set.has(cls)) {
          set.delete(cls);
          return false;
        }
        set.add(cls);
        return true;
      }
      if (force) {
        set.add(cls);
        return true;
      }
      set.delete(cls);
      return false;
    },
    contains: (cls) => set.has(cls)
  };
}

function createMockElement(tagName) {
  const listeners = new Map();
  const el = {
    tagName: tagName.toUpperCase(),
    className: '',
    style: {},
    children: [],
    href: '',
    target: '',
    rel: '',
    src: '',
    alt: '',
    get firstChild() {
      return el.children.length > 0 ? el.children[0] : null;
    },
    classList: createMockClassList(),
    appendChild(child) {
      el.children.push(child);
      return child;
    },
    removeChild(child) {
      const idx = el.children.indexOf(child);
      if (idx >= 0) el.children.splice(idx, 1);
      return child;
    },
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(fn);
    },
    dispatchEvent(type) {
      const list = listeners.get(type) || [];
      for (const fn of list) fn({ type, target: el });
    }
  };
  return el;
}

function createMockDoc() {
  return {
    createElement: (tag) => createMockElement(tag)
  };
}

function createInitialBannerDOM(doc) {
  const promoBanner = doc.createElement('div');
  const bannerTrack = doc.createElement('div');
  const bannerDots = doc.createElement('div');
  const bannerCloseBtn = doc.createElement('button');

  for (let i = 0; i < 3; i += 1) {
    const slide = doc.createElement('div');
    slide.className = 'banner-slide';
    slide.dataset = { fallback: String(i) };
    bannerTrack.appendChild(slide);

    const dot = doc.createElement('span');
    dot.className = i === 0 ? 'indicator active' : 'indicator';
    if (i === 0) dot.classList.add('active');
    bannerDots.appendChild(dot);
  }

  return { promoBanner, bannerTrack, bannerDots, bannerCloseBtn };
}

function createFakeTimers() {
  let nextId = 1;
  const active = new Map();
  return {
    setIntervalImpl(fn, ms) {
      const id = nextId++;
      active.set(id, { fn, ms });
      return id;
    },
    clearIntervalImpl(id) {
      active.delete(id);
    },
    count: () => active.size,
    getIntervals: () => Array.from(active.values())
  };
}

const HASH_1 = '0123456789abcdef0123456789abcdef';
const HASH_2 = 'fedcba9876543210fedcba9876543210';
const HASH_3 = 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa';

test('Portal Banner — preserves static gradients on empty manifest and fetch failure', async () => {
  for (const scenario of ['empty', 'http_error', 'network_error']) {
    const doc = createMockDoc();
    const dom = createInitialBannerDOM(doc);
    const timers = createFakeTimers();

    const fetchImpl = async () => {
      if (scenario === 'network_error') throw new Error('offline');
      if (scenario === 'http_error') return { ok: false, status: 503 };
      return { ok: true, json: async () => [] };
    };

    const ctrl = createBannerController({
      ...dom,
      doc,
      fetchImpl,
      loadImageImpl: async () => true,
      setIntervalImpl: timers.setIntervalImpl,
      clearIntervalImpl: timers.clearIntervalImpl
    });

    await ctrl.loadPromise;
    assert.equal(dom.bannerTrack.children.length, 3);
    assert.equal(dom.bannerDots.children.length, 3);
    assert.equal(dom.bannerTrack.children[0].dataset.fallback, '0');
    assert.equal(timers.count(), 1);
    assert.equal(timers.getIntervals()[0].ms, 5000);
  }
});

test('Portal Banner — single valid ad stays static with 1 indicator; multiple rotate on 5s interval', async () => {
  const doc1 = createMockDoc();
  const dom1 = createInitialBannerDOM(doc1);
  const timers1 = createFakeTimers();
  const ctrl1 = createBannerController({
    ...dom1,
    doc: doc1,
    fetchImpl: async () => ({
      ok: true,
      json: async () => [{
        id: 'ad-1',
        title: 'Single Promo',
        mobile_image_url: `/api/ads/images/${HASH_1}.png`,
        kiosk_image_url: `/api/ads/images/${HASH_2}.png`,
        link_url: 'https://example.com/promo',
        is_active: true
      }]
    }),
    loadImageImpl: async (src) => src === `/api/ads/images/${HASH_1}.png`,
    setIntervalImpl: timers1.setIntervalImpl,
    clearIntervalImpl: timers1.clearIntervalImpl
  });

  await ctrl1.loadPromise;
  assert.equal(dom1.bannerTrack.children.length, 1);
  assert.equal(dom1.bannerDots.children.length, 1);
  assert.equal(timers1.count(), 0);
  assert.equal(dom1.bannerTrack.children[0].tagName, 'A');
  assert.equal(dom1.bannerTrack.children[0].href, 'https://example.com/promo');
  assert.equal(dom1.bannerTrack.children[0].children[0].src, `/api/ads/images/${HASH_1}.png`);
  assert.equal(dom1.bannerTrack.children[0].children[0].alt, 'Single Promo');

  const doc2 = createMockDoc();
  const dom2 = createInitialBannerDOM(doc2);
  const timers2 = createFakeTimers();
  const ctrl2 = createBannerController({
    ...dom2,
    doc: doc2,
    fetchImpl: async () => ({
      ok: true,
      json: async () => [
        { id: 'ad-1', title: 'First', mobile_image_url: `/api/ads/images/${HASH_1}.png`, is_active: true },
        { id: 'ad-2', title: 'Second', mobile_image_url: `/api/ads/images/${HASH_2}.webp`, is_active: true }
      ]
    }),
    loadImageImpl: async () => true,
    setIntervalImpl: timers2.setIntervalImpl,
    clearIntervalImpl: timers2.clearIntervalImpl
  });

  await ctrl2.loadPromise;
  assert.equal(dom2.bannerTrack.children.length, 2);
  assert.equal(dom2.bannerDots.children.length, 2);
  assert.equal(timers2.count(), 1);
  assert.equal(timers2.getIntervals()[0].ms, 5000);
  assert.equal(dom2.bannerTrack.children[0].children[0].src, `/api/ads/images/${HASH_1}.png`);
  assert.equal(dom2.bannerTrack.children[1].children[0].src, `/api/ads/images/${HASH_2}.webp`);

  timers2.getIntervals()[0].fn();
  assert.equal(dom2.bannerTrack.style.transform, 'translateX(-100%)');
  assert.equal(dom2.bannerDots.children[1].classList.contains('active'), true);
});

test('Portal Banner — partial and total image failures preserve order or fall back to gradients', async () => {
  const docPartial = createMockDoc();
  const domPartial = createInitialBannerDOM(docPartial);
  const timersPartial = createFakeTimers();
  const ctrlPartial = createBannerController({
    ...domPartial,
    doc: docPartial,
    fetchImpl: async () => ({
      ok: true,
      json: async () => [
        { id: 'ad-1', title: 'Good 1', mobile_image_url: `/api/ads/images/${HASH_1}.png`, is_active: true },
        { id: 'ad-2', title: 'Broken', mobile_image_url: `/api/ads/images/${HASH_2}.jpg`, is_active: true },
        { id: 'ad-3', title: 'Good 2', mobile_image_url: `/api/ads/images/${HASH_3}.webp`, is_active: true }
      ]
    }),
    loadImageImpl: async (src) => src !== `/api/ads/images/${HASH_2}.jpg`,
    setIntervalImpl: timersPartial.setIntervalImpl,
    clearIntervalImpl: timersPartial.clearIntervalImpl
  });

  await ctrlPartial.loadPromise;
  assert.equal(domPartial.bannerTrack.children.length, 2);
  assert.equal(domPartial.bannerDots.children.length, 2);
  assert.equal(domPartial.bannerTrack.children[0].children[0].src, `/api/ads/images/${HASH_1}.png`);
  assert.equal(domPartial.bannerTrack.children[1].children[0].src, `/api/ads/images/${HASH_3}.webp`);

  const docTotal = createMockDoc();
  const domTotal = createInitialBannerDOM(docTotal);
  const timersTotal = createFakeTimers();
  const ctrlTotal = createBannerController({
    ...domTotal,
    doc: docTotal,
    fetchImpl: async () => ({
      ok: true,
      json: async () => [
        { id: 'ad-1', title: 'Broken', mobile_image_url: `/api/ads/images/${HASH_1}.png`, is_active: true }
      ]
    }),
    loadImageImpl: async () => false,
    setIntervalImpl: timersTotal.setIntervalImpl,
    clearIntervalImpl: timersTotal.clearIntervalImpl
  });

  await ctrlTotal.loadPromise;
  assert.equal(domTotal.bannerTrack.children.length, 3);
  assert.equal(domTotal.bannerTrack.children[0].dataset.fallback, '0');
});

test('Portal Banner — rejects unsafe image paths and non-navigable destination links', async () => {
  assert.equal(isValidMobileAdImagePath(`/api/ads/images/${HASH_1}.png`), true);
  assert.equal(isValidMobileAdImagePath(`https://evil.test/api/ads/images/${HASH_1}.png`), false);
  assert.equal(isValidMobileAdImagePath(`/api/ads/images/${HASH_1}.gif`), false);
  assert.equal(isValidMobileAdImagePath(`/api/ads/images/${HASH_1}.png?v=1`), false);
  assert.equal(isValidMobileAdImagePath('/api/ads/images/../secret.png'), false);

  assert.equal(parseSafeAdLinkUrl('https://xeroxgo.example/offer'), 'https://xeroxgo.example/offer');
  assert.equal(parseSafeAdLinkUrl('javascript:alert(1)'), null);
  assert.equal(parseSafeAdLinkUrl('https://user:pass@example.com/'), null);
  assert.equal(parseSafeAdLinkUrl('/relative/path'), null);

  const doc = createMockDoc();
  const dom = createInitialBannerDOM(doc);
  const timers = createFakeTimers();
  const ctrl = createBannerController({
    ...dom,
    doc,
    fetchImpl: async () => ({
      ok: true,
      json: async () => [
        { id: 'unsafe-img', title: 'Bad Img', mobile_image_url: 'https://cdn.evil/x.png', is_active: true },
        {
          id: 'unsafe-link',
          title: 'Safe Img Unsafe Link',
          mobile_image_url: `/api/ads/images/${HASH_1}.jpg`,
          link_url: 'javascript:alert(1)',
          is_active: true
        }
      ]
    }),
    loadImageImpl: async () => true,
    setIntervalImpl: timers.setIntervalImpl,
    clearIntervalImpl: timers.clearIntervalImpl
  });

  await ctrl.loadPromise;
  assert.equal(dom.bannerTrack.children.length, 1);
  assert.equal(dom.bannerTrack.children[0].tagName, 'DIV');
  assert.equal(dom.bannerTrack.children[0].href, '');
});

test('Portal Banner — dismissal during async loading stops timer and prevents reopening', async () => {
  const doc = createMockDoc();
  const dom = createInitialBannerDOM(doc);
  const timers = createFakeTimers();

  let resolveFetch;
  const fetchPromise = new Promise((resolve) => {
    resolveFetch = resolve;
  });

  const ctrl = createBannerController({
    ...dom,
    doc,
    fetchImpl: () => fetchPromise,
    loadImageImpl: async () => true,
    setIntervalImpl: timers.setIntervalImpl,
    clearIntervalImpl: timers.clearIntervalImpl
  });

  assert.equal(timers.count(), 1);
  dom.bannerCloseBtn.dispatchEvent('click');
  assert.equal(dom.promoBanner.style.display, 'none');
  assert.equal(timers.count(), 0);
  assert.equal(ctrl.isDismissed(), true);

  resolveFetch({
    ok: true,
    json: async () => [
      { id: 'ad-1', title: 'Late 1', mobile_image_url: `/api/ads/images/${HASH_1}.png`, is_active: true },
      { id: 'ad-2', title: 'Late 2', mobile_image_url: `/api/ads/images/${HASH_2}.png`, is_active: true }
    ]
  });

  await ctrl.loadPromise;
  assert.equal(dom.promoBanner.style.display, 'none');
  assert.equal(dom.bannerTrack.children.length, 3);
  assert.equal(dom.bannerTrack.children[0].dataset.fallback, '0');
  assert.equal(timers.count(), 0);
});

test('Portal Banner — bounds candidates to 20, limits concurrency, requires is_active===true, and reuses loaded img elements', async () => {
  const doc = createMockDoc();
  const dom = createInitialBannerDOM(doc);
  const timers = createFakeTimers();

  const manifest = [];
  manifest.push({ id: 'missing-active', title: 'No Flag', mobile_image_url: `/api/ads/images/${HASH_1}.png` });
  for (let i = 0; i < 25; i += 1) {
    const hex = i.toString(16).padStart(32, '0');
    manifest.push({
      id: `ad-${i}`,
      title: `Promo ${i}`,
      mobile_image_url: `/api/ads/images/${hex}.png`,
      is_active: true
    });
  }

  let inFlight = 0;
  let maxInFlight = 0;
  const createdImgs = new Map();

  const ctrl = createBannerController({
    ...dom,
    doc,
    fetchImpl: async () => ({ ok: true, json: async () => manifest }),
    loadImageImpl: async (src) => {
      inFlight += 1;
      if (inFlight > maxInFlight) maxInFlight = inFlight;
      await new Promise((r) => setTimeout(r, 5));
      inFlight -= 1;
      const imgEl = doc.createElement('img');
      imgEl.src = src;
      createdImgs.set(src, imgEl);
      return { ok: true, img: imgEl };
    },
    setIntervalImpl: timers.setIntervalImpl,
    clearIntervalImpl: timers.clearIntervalImpl
  });

  await ctrl.loadPromise;
  assert.equal(dom.bannerTrack.children.length, 20);
  assert.equal(dom.bannerDots.children.length, 20);
  assert.ok(maxInFlight <= 4, `expected <= 4 concurrent image loads, got ${maxInFlight}`);
  const firstSrc = `/api/ads/images/${(0).toString(16).padStart(32, '0')}.png`;
  assert.equal(dom.bannerTrack.children[0].children[0], createdImgs.get(firstSrc));
});

test('Portal Banner — dismissal while images are being prepared prevents slide replacement', async () => {
  const doc = createMockDoc();
  const dom = createInitialBannerDOM(doc);
  const timers = createFakeTimers();

  let resolveImage;
  const imageGate = new Promise((resolve) => {
    resolveImage = resolve;
  });
  let loadCalls = 0;

  const ctrl = createBannerController({
    ...dom,
    doc,
    fetchImpl: async () => ({
      ok: true,
      json: async () => [
        { id: 'ad-1', title: 'Prep 1', mobile_image_url: `/api/ads/images/${HASH_1}.png`, is_active: true },
        { id: 'ad-2', title: 'Prep 2', mobile_image_url: `/api/ads/images/${HASH_2}.png`, is_active: true }
      ]
    }),
    loadImageImpl: async () => {
      loadCalls += 1;
      await imageGate;
      return { ok: true, img: doc.createElement('img') };
    },
    setIntervalImpl: timers.setIntervalImpl,
    clearIntervalImpl: timers.clearIntervalImpl
  });

  while (loadCalls === 0) {
    await new Promise((r) => setTimeout(r, 1));
  }

  dom.bannerCloseBtn.dispatchEvent('click');
  assert.equal(ctrl.isDismissed(), true);
  assert.equal(timers.count(), 0);

  resolveImage();
  await ctrl.loadPromise;

  assert.equal(dom.promoBanner.style.display, 'none');
  assert.equal(dom.bannerTrack.children.length, 3);
  assert.equal(dom.bannerTrack.children[0].dataset.fallback, '0');
  assert.equal(timers.count(), 0);
});
