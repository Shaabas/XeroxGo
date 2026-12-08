(function (root, factory) {
  if (typeof module === 'object' && module.exports) {
    module.exports = factory();
  } else {
    root.XeroxGoIndependentUpload = factory();
  }
}(typeof self !== 'undefined' ? self : this, function () {
  'use strict';

  const MAX_SOURCE_SIZE_BYTES = 50_000_000;
  const TUS_CHUNK_SIZE_BYTES = 6 * 1024 * 1024;
  const MAX_CONCURRENT_UPLOADS = 2;

  function buildUploadFingerprint(draftId, documentId, attemptId, sizeBytes) {
    return `tus:draft:${draftId}:doc:${documentId}:att:${attemptId}:size:${sizeBytes}`;
  }

  async function computeFileSHA256Hex(file, subtleCrypto) {
    const subtle = subtleCrypto || (typeof crypto !== 'undefined' && crypto.subtle);
    if (!subtle || typeof subtle.digest !== 'function') {
      throw new Error('WebCrypto subtle.digest is required for SHA-256 calculation');
    }
    const buf = typeof file.arrayBuffer === 'function' ? await file.arrayBuffer() : file;
    const digest = await subtle.digest('SHA-256', buf);
    return Array.from(new Uint8Array(digest))
      .map((b) => b.toString(16).padStart(2, '0'))
      .join('');
  }

  function createUploadQueue(options = {}) {
    const maxConcurrent = Math.max(1, Math.min(MAX_CONCURRENT_UPLOADS, Number(options.maxConcurrent || MAX_CONCURRENT_UPLOADS)));
    let active = 0;
    const pending = [];

    function pump() {
      while (active < maxConcurrent && pending.length > 0) {
        const next = pending.shift();
        active += 1;
        Promise.resolve()
          .then(next.task)
          .then(
            (val) => {
              active -= 1;
              pump();
              next.resolve(val);
            },
            (err) => {
              active -= 1;
              pump();
              next.reject(err);
            }
          );
      }
    }

    return {
      enqueue(task) {
        return new Promise((resolve, reject) => {
          pending.push({ task, resolve, reject });
          pump();
        });
      },
      stats() {
        return { active, queued: pending.length, maxConcurrent };
      },
    };
  }

  const defaultUploadQueue = createUploadQueue({ maxConcurrent: MAX_CONCURRENT_UPLOADS });

  function createTusUploadConfig({ file, admission, onProgress, onSuccess, onError }) {
    if (!admission || !admission.upload || !admission.upload.endpoint || !admission.upload.token) {
      throw new Error('Missing signed upload grant');
    }
    const fp = buildUploadFingerprint(
      admission.draft_id,
      admission.document_id,
      admission.attempt_id,
      file.size
    );
    return {
      endpoint: admission.upload.endpoint,
      chunkSize: TUS_CHUNK_SIZE_BYTES,
      uploadDataDuringCreation: true,
      removeFingerprintOnSuccess: true,
      retryDelays: [0, 1000, 3000],
      fingerprint: () => Promise.resolve(fp),
      headers: {
        'x-signature': admission.upload.token,
        'x-upsert': 'false',
      },
      metadata: {
        bucketName: admission.upload.bucket,
        objectName: admission.object_key,
        contentType: file.type || 'application/octet-stream',
        cacheControl: '3600',
      },
      onProgress,
      onSuccess,
      onError,
    };
  }

  async function admitDocument({ file, fetchImpl, subtleCrypto }) {
    if (!file || typeof file.size !== 'number' || file.size <= 0) {
      throw new Error('File must be non-empty');
    }
    if (file.size > MAX_SOURCE_SIZE_BYTES) {
      throw new Error(`File exceeds maximum size of ${MAX_SOURCE_SIZE_BYTES} bytes`);
    }
    const doFetch = fetchImpl || fetch;
    const expectedSha256 = await computeFileSHA256Hex(file, subtleCrypto);
    const admitRes = await doFetch('/api/drafts/documents', {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        filename: file.name || 'document',
        content_type: file.type || 'application/octet-stream',
        expected_size_bytes: file.size,
        expected_sha256: expectedSha256,
      }),
    });
    const admission = await admitRes.json();
    if (!admitRes.ok) {
      throw new Error(admission.error || `Document admission failed (${admitRes.status})`);
    }
    if (typeof admission.expected_size_bytes !== 'number') {
      admission.expected_size_bytes = file.size;
    }
    if (!admission.expected_sha256) {
      admission.expected_sha256 = expectedSha256;
    }
    return admission;
  }

  async function validateFileAgainstAdmission(file, admission, subtleCrypto) {
    if (!admission || typeof admission.expected_size_bytes !== 'number' || !admission.expected_sha256) {
      throw new Error('Existing admission missing size or checksum expectations');
    }
    if (file.size !== admission.expected_size_bytes) {
      throw new Error(`File size mismatch on retry: got ${file.size}, expected ${admission.expected_size_bytes}`);
    }
    const actualSha = await computeFileSHA256Hex(file, subtleCrypto);
    if (actualSha.toLowerCase() !== String(admission.expected_sha256).toLowerCase()) {
      throw new Error('File SHA-256 mismatch against existing admission');
    }
  }

  async function uploadDocumentIndependently({
    file,
    existingAdmission = null,
    expectedDraftId = null,
    onAdmission = null,
    onUploaded = null,
    alreadyUploaded = false,
    signal,
    fetchImpl,
    tusLib,
    subtleCrypto,
    queue,
    onProgress,
    pollIntervalMs = 500,
    maxPollAttempts = 120,
  }) {
    if (!file || typeof file.size !== 'number' || file.size <= 0) {
      throw new Error('File must be non-empty');
    }
    if (file.size > MAX_SOURCE_SIZE_BYTES) {
      throw new Error(`File exceeds maximum size of ${MAX_SOURCE_SIZE_BYTES} bytes`);
    }

    const rawFetch = fetchImpl || fetch;
    const doFetch = (url, options) => rawFetch(url, { ...options, signal });
    signal?.throwIfAborted();
    let admission = existingAdmission;
    let docState;
    const expiredDraft = () => Object.assign(new Error('Your document session expired. Remove the expired documents and add them again.'), { status: 410 });
    const documentURL = () => `/api/drafts/documents/${encodeURIComponent(admission.document_id)}`;
    async function readDocument() {
      const response = await doFetch(documentURL(), { method: 'GET', credentials: 'same-origin' });
      const state = await response.json();
      if (!response.ok) throw Object.assign(new Error(state.error || `Status check failed (${response.status})`), { status: response.status });
      if (state.draft_id !== admission.draft_id || state.document_id !== admission.document_id || state.attempt_id !== admission.attempt_id) {
        throw expiredDraft();
      }
      return state;
    }
    async function pollVerification(state) {
      for (let i = 0; state.state === 'VERIFYING' && i < maxPollAttempts; i++) {
        await new Promise(resolve => setTimeout(resolve, pollIntervalMs));
        signal?.throwIfAborted();
        state = await readDocument();
      }
      return state;
    }

    if (admission) {
      if (expectedDraftId && admission.draft_id !== expectedDraftId) throw expiredDraft();
      await validateFileAgainstAdmission(file, admission, subtleCrypto);
      docState = await readDocument();
      if (docState.state === 'VERIFYING') docState = await pollVerification(docState);
      if (docState.state === 'VERIFIED_SOURCE' || docState.state === 'VERIFYING') return docState;
      const expiredGrant = docState.state === 'UPLOADING' && !alreadyUploaded
        && Date.parse(docState.token_expires_at || admission.token_expires_at) <= Date.now();
      if (['FAILED', 'REVOKED', 'EXPIRED', 'DELETED'].includes(docState.state) || expiredGrant) {
        // Fence any attempt that can still be completed before acquiring a new grant.
        if (docState.state === 'FAILED' || expiredGrant) {
          const revoked = await doFetch(documentURL(), { method: 'DELETE', credentials: 'same-origin' });
          if (!revoked.ok) throw Object.assign(new Error('Could not revoke the previous upload. Retry the document.'), { status: revoked.status });
        }
        admission = null;
        alreadyUploaded = false;
      } else if (docState.state !== 'UPLOADING') {
        throw new Error('Document upload status is unavailable. Retry the document.');
      }
    }
    if (!admission) {
      admission = await admitDocument({ file, fetchImpl: doFetch, subtleCrypto });
      onAdmission?.(admission);
      if (expectedDraftId && admission.draft_id !== expectedDraftId) throw expiredDraft();
    }

    const tus = tusLib || (typeof window !== 'undefined' && window.tus);
    if (!alreadyUploaded && (!tus || typeof tus.Upload !== 'function')) throw new Error('tus-js-client is required');

    const runUpload = () => new Promise((resolve, reject) => {
      signal?.throwIfAborted();
      const finish = (err) => {
        signal?.removeEventListener('abort', abort);
        if (err) reject(err);
        else resolve();
      };
      const cfg = createTusUploadConfig({
        file,
        admission,
        onProgress,
        onSuccess: () => finish(),
        onError: (err) => finish(err instanceof Error ? err : new Error(String(err))),
      });
      const upload = new tus.Upload(file, cfg);
      const abort = () => {
        Promise.resolve().then(() => upload.abort()).catch(() => {});
        finish(signal.reason || new DOMException('Upload cancelled', 'AbortError'));
      };
      signal?.addEventListener('abort', abort, { once: true });
      const startUpload = () => { if (!signal?.aborted) upload.start(); };
      if (typeof upload.findPreviousUploads === 'function') {
        Promise.resolve(upload.findPreviousUploads()).then((prev) => {
          if (Array.isArray(prev) && prev.length > 0 && typeof upload.resumeFromPreviousUpload === 'function') {
            upload.resumeFromPreviousUpload(prev[0]);
          }
          startUpload();
        }, () => {
          startUpload();
        });
      } else {
        startUpload();
      }
    });

    const activeQueue = queue || defaultUploadQueue;
    if (!alreadyUploaded) {
      await activeQueue.enqueue(runUpload);
      onUploaded?.();
    }
    signal?.throwIfAborted();

    const compRes = await doFetch(documentURL() + '/complete', {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ attempt_id: admission.attempt_id }),
    });
    docState = await compRes.json();
    if (!compRes.ok) {
      throw Object.assign(new Error(docState.error || `Completion failed (${compRes.status})`), { status: compRes.status });
    }
    return pollVerification(docState);
  }

  return {
    MAX_SOURCE_SIZE_BYTES,
    TUS_CHUNK_SIZE_BYTES,
    MAX_CONCURRENT_UPLOADS,
    defaultUploadQueue,
    buildUploadFingerprint,
    computeFileSHA256Hex,
    createUploadQueue,
    createTusUploadConfig,
    admitDocument,
    uploadDocumentIndependently,
  };
}));
