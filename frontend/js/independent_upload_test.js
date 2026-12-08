const test = require('node:test');
const assert = require('node:assert/strict');
const {
  MAX_SOURCE_SIZE_BYTES,
  TUS_CHUNK_SIZE_BYTES,
  buildUploadFingerprint,
  createUploadQueue,
  createTusUploadConfig,
  uploadDocumentIndependently,
} = require('./independent_upload.js');

test('Fingerprint isolation — scoped to draft, document, attempt, and size', () => {
  const fpA = buildUploadFingerprint('dft_1', 'doc_1', 'att_1', 1024);
  const fpB = buildUploadFingerprint('dft_2', 'doc_1', 'att_1', 1024);
  const fpC = buildUploadFingerprint('dft_1', 'doc_1', 'att_2', 1024);
  assert.notEqual(fpA, fpB);
  assert.notEqual(fpA, fpC);
  assert.ok(fpA.includes('dft_1') && fpA.includes('doc_1') && fpA.includes('att_1'));
});

test('Tus upload config — enforces 6 MiB chunks, x-signature, and x-upsert=false', () => {
  const cfg = createTusUploadConfig({
    file: { size: 1234, type: 'application/pdf' },
    admission: {
      draft_id: 'dft_1',
      document_id: 'doc_1',
      attempt_id: 'att_1',
      object_key: 'drafts/dft_1/doc_1/att_1/source',
      upload: {
        bucket: 'xeroxgo-documents',
        endpoint: 'https://proj.storage.supabase.co/storage/v1/upload/resumable/sign',
        token: 'tok_test',
      },
    },
  });
  assert.equal(cfg.chunkSize, 6 * 1024 * 1024);
  assert.equal(cfg.chunkSize, TUS_CHUNK_SIZE_BYTES);
  assert.equal(cfg.headers['x-signature'], 'tok_test');
  assert.equal(cfg.headers['x-upsert'], 'false');
  assert.equal(cfg.metadata.objectName, 'drafts/dft_1/doc_1/att_1/source');
});

test('Browser upload concurrency — queue caps simultaneous uploads at 2', async () => {
  const queue = createUploadQueue({ maxConcurrent: 2 });
  let current = 0;
  let maxObserved = 0;

  const makeTask = (ms) => queue.enqueue(async () => {
    current += 1;
    if (current > maxObserved) maxObserved = current;
    await new Promise((r) => setTimeout(r, ms));
    current -= 1;
    return true;
  });

  await Promise.all([makeTask(30), makeTask(30), makeTask(30), makeTask(30)]);
  assert.equal(maxObserved, 2);
});

test('Independent upload — rejects > 50,000,000 bytes and completes valid multi-file flow', async () => {
  await assert.rejects(
    () => uploadDocumentIndependently({ file: { size: MAX_SOURCE_SIZE_BYTES + 1 } }),
    /50000000/
  );

  const subtleMock = {
    digest: async () => new Uint8Array(32).fill(0xab).buffer,
  };
  let pollCount = 0;
  const fetchMock = async (url) => {
    if (url === '/api/drafts/documents') {
      return {
        ok: true,
        status: 201,
        json: async () => ({
          draft_id: 'dft_1',
          document_id: 'doc_1',
          attempt_id: 'att_1',
          object_key: 'drafts/dft_1/doc_1/att_1/source',
          upload: {
            bucket: 'xeroxgo-documents',
            endpoint: 'https://proj.storage.supabase.co/storage/v1/upload/resumable/sign',
            token: 'tok_1',
          },
        }),
      };
    }
    if (url === '/api/drafts/documents/doc_1/complete') {
      return {
        ok: true,
        status: 202,
        json: async () => ({ document_id: 'doc_1', state: 'VERIFYING' }),
      };
    }
    pollCount += 1;
    return {
      ok: true,
      status: 200,
      json: async () => ({ document_id: 'doc_1', state: 'VERIFIED_SOURCE' }),
    };
  };
  class FakeTusUpload {
    constructor(_file, opts) { this.opts = opts; }
    start() { setTimeout(() => this.opts.onSuccess(), 5); }
  }

  const out = await uploadDocumentIndependently({
    file: { name: 'doc.pdf', size: 1024, type: 'application/pdf', arrayBuffer: async () => new ArrayBuffer(8) },
    fetchImpl: fetchMock,
    tusLib: { Upload: FakeTusUpload },
    subtleCrypto: subtleMock,
    queue: createUploadQueue({ maxConcurrent: 2 }),
    pollIntervalMs: 5,
  });
  assert.equal(out.state, 'VERIFIED_SOURCE');
  assert.equal(pollCount, 1);
});

test('Resumption and default shared queue — failed initial transfer retries existing attempt without re-signing', async () => {
  let signCalls = 0;
  let resumedFrom = null;
  let active = 0;
  let maxActive = 0;
  let attemptNum = 0;

  const expectedSha = 'ab'.repeat(32);
  const subtleMock = {
    digest: async (alg, buf) => {
      const bytes = new Uint8Array(buf);
      if (bytes.length > 0 && bytes[0] === 0x99) {
        return new Uint8Array(32).fill(0x99).buffer;
      }
      return new Uint8Array(32).fill(0xab).buffer;
    },
  };

  const fetchMock = async (url) => {
    if (url === '/api/drafts/documents') {
      signCalls += 1;
      return {
        ok: true,
        status: 201,
        json: async () => ({
          draft_id: 'dft_r',
          document_id: 'doc_resume',
          attempt_id: 'att_r1',
          object_key: 'drafts/dft_r/doc_resume/att_r1/source',
          expected_size_bytes: 2048,
          expected_sha256: expectedSha,
          upload: {
            bucket: 'xeroxgo-documents',
            endpoint: 'https://proj.storage.supabase.co/storage/v1/upload/resumable/sign',
            token: 'tok_r1',
          },
        }),
      };
    }
    if (url === '/api/drafts/documents/doc_resume/complete') {
      return {
        ok: true,
        status: 202,
        json: async () => ({ document_id: 'doc_resume', state: 'VERIFYING' }),
      };
    }
    return {
      ok: true,
      status: 200,
      json: async () => ({ document_id: 'doc_resume', state: 'VERIFIED_SOURCE' }),
    };
  };

  class FailThenResumeTus {
    constructor(_file, opts) {
      this.opts = opts;
      this.fp = null;
    }
    async findPreviousUploads() {
      this.fp = await this.opts.fingerprint();
      if (attemptNum === 0) return [];
      return [{ uploadUrl: 'https://proj.storage.supabase.co/storage/v1/upload/resumable/sign/res_1', urlStorageKey: this.fp }];
    }
    resumeFromPreviousUpload(prev) {
      resumedFrom = prev;
    }
    start() {
      attemptNum += 1;
      active += 1;
      if (active > maxActive) maxActive = active;
      setTimeout(() => {
        active -= 1;
        if (attemptNum === 1) {
          this.opts.onError(new Error('transient network drop'));
        } else {
          this.opts.onSuccess();
        }
      }, 15);
    }
  }

  const file = {
    name: 'r.pdf',
    size: 2048,
    type: 'application/pdf',
    arrayBuffer: async () => new Uint8Array([0x01]).buffer,
  };

  let capturedAdmission = null;
  await assert.rejects(
    () => uploadDocumentIndependently({
      file,
      onAdmission: (adm) => { capturedAdmission = adm; },
      fetchImpl: fetchMock,
      tusLib: { Upload: FailThenResumeTus },
      subtleCrypto: subtleMock,
      pollIntervalMs: 5,
    }),
    /transient network drop/
  );

  assert.ok(capturedAdmission && capturedAdmission.attempt_id === 'att_r1');
  assert.equal(signCalls, 1);

  // Retry with mismatched file size/checksum must fail before touching TUS or re-signing.
  await assert.rejects(
    () => uploadDocumentIndependently({
      file: { name: 'other.pdf', size: 1024, type: 'application/pdf', arrayBuffer: async () => new Uint8Array([0x01]).buffer },
      existingAdmission: capturedAdmission,
      fetchImpl: fetchMock,
      tusLib: { Upload: FailThenResumeTus },
      subtleCrypto: subtleMock,
    }),
    /size mismatch/i
  );
  await assert.rejects(
    () => uploadDocumentIndependently({
      file: { name: 'other.pdf', size: 2048, type: 'application/pdf', arrayBuffer: async () => new Uint8Array([0x99]).buffer },
      existingAdmission: capturedAdmission,
      fetchImpl: fetchMock,
      tusLib: { Upload: FailThenResumeTus },
      subtleCrypto: subtleMock,
    }),
    /SHA-256 mismatch/i
  );

  // Retry with the exact same file resumes existing attempt without another admission request.
  const results = await Promise.all([1, 2, 3].map(() => uploadDocumentIndependently({
    file,
    existingAdmission: capturedAdmission,
    fetchImpl: fetchMock,
    tusLib: { Upload: FailThenResumeTus },
    subtleCrypto: subtleMock,
    pollIntervalMs: 5,
  })));

  assert.equal(signCalls, 1, 'retry must not issue another admission request');
  assert.ok(resumedFrom && resumedFrom.urlStorageKey.includes('att_r1'));
  assert.equal(maxActive, 2);
  assert.ok(results.every((r) => r.state === 'VERIFIED_SOURCE'));
});
