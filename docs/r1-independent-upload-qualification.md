# R1: Independent Document Upload Qualification Findings

## Verdict

Direct signed resumable browser uploads via `tus-js-client` (`4.3.1` pinned) are **qualified** against XeroxGo's hosted Supabase Storage (`xeroxgo-documents` private bucket) and provide a viable foundation for Option B.

## Verified Protocol & Endpoint Details

1. **Backend signing endpoint:** `POST {XEROXGO_STORAGE_URL}/storage/v1/object/upload/sign/{bucket}/{object_key}`
   - Authenticated server-side with `apikey: {XEROXGO_STORAGE_SECRET_KEY}` (never exposed to the browser).
   - **Important:** Supabase's Fastify server rejects empty request bodies when `Content-Type: application/json` is set (`400 InvalidRequest: Body cannot be empty when content-type is set to 'application/json'`). Sending `{}` succeeds with `200 OK` and returns `{ url, token }`.
   - The returned JWT (`HS512`) embeds `url: "{bucket}/{object_key}"`, `upsert: false`, `scope: "upload"`, `iat`, and `exp` (`exp - iat = 7200s` / 2 hours observed).
2. **Browser direct TUS endpoint:** `https://<project-ref>.storage.supabase.co/storage/v1/upload/resumable/sign`
   - **Important:** `/storage/v1/upload/resumable` (without `/sign`) expects a user JWT in `Authorization: Bearer ...` and rejects `x-signature`-only requests with `400 {"statusCode":"403","code":"AccessDenied","error":"Unauthorized","message":"Invalid Compact JWS"}`.
   - `/storage/v1/upload/resumable/sign` accepts `x-signature: <token>` + `x-upsert: false`, `chunkSize: 6 * 1024 * 1024` (6 MiB), and `Tus-Resumable: 1.0.0` with browser CORS working from `http://127.0.0.1:<port>`.
3. **Dependency version:** `tus-js-client@4.3.1` (exact pin in `frontend/package.json`).
4. **Browser resume fingerprints:** Scoped to upload identity (`tus:<upload_id>:<object_key>:<size_bytes>`) so identical files across different drafts or uploads do not collide.

## Verified Live Qualification Results (`xeroxgo-documents`, `qualification/r1/<run-id>/`)

| Check | Result | Observed Status / Notes |
| --- | --- | --- |
| `49,999,999` bytes upload + backend SHA-256 | Pass | `201`/`204` TUS, `200` `/qualify/complete` |
| `50,000,000` bytes upload + backend SHA-256 | Pass | `201`/`204` TUS, `200` `/qualify/complete` |
| `50,000,001` bytes admission + storage enforcement | Pass | App `/qualify/sign` -> `413`; Supabase TUS `POST` -> `413 Maximum size exceeded` |
| Three 40 MB docs in one shared draft (`125,829,120` bytes > 50 MB, max 2 simultaneous) | Pass | All 3 uploaded to distinct keys under `draft-shared-multi` and SHA-256 verified (`200`) |
| Interrupted upload resumption (15 MiB, 6 MiB chunks) | Pass | Interrupted after `6,291,456` bytes; resumed on same TUS resource URL via `HEAD` (`200`, `Upload-Offset: 6291456`) to `15,728,640` bytes (`200` `/qualify/complete`) |
| Browser CORS (`127.0.0.1` -> `*.storage.supabase.co`) | Pass | Preflight and TUS `POST`/`PATCH`/`HEAD` succeeded in headless Chrome |
| Missing / invalid / wrong-path `x-signature` | Pass | All three rejected by Supabase with HTTP `400` |
| Client `x-upsert: true` overwrite attempt | Pass | Rejected by Supabase with HTTP `409 The resource already exists`; original `1024`-byte object preserved |
| Concurrent reuse of one signed token before publication | Pass | Two concurrent `POST`s both returned `201` with distinct TUS resource IDs; after first completed (`200`), competing upload failed with `409 The resource already exists`, competing completion failed with `409`, and `1024`-byte object was preserved |
| Duplicate completion | Pass | Rejected by harness with `409 Conflict` |
| Cross-draft completion | Pass | Rejected by harness with `403 Forbidden` |
| Revoked authorization completion | Pass | Rejected by harness with `403 Forbidden` |
| Actual uploaded size / SHA-256 mismatch vs recorded expectations | Pass | Rejected by harness with `422 Unprocessable Entity` (client cannot override recorded expectations on `/qualify/complete`) |
| Storage cleanup & zero remaining check | Pass | All test objects deleted (`remaining_count: 0`) |

## Overwrite, Concurrent Reuse, Cleanup & Pending Checks

- **Overwrite:** Even when a client forces `x-upsert: true`, the signed token's embedded `"upsert": false` claim causes Supabase to reject overwriting an existing object (`409 The resource already exists`).
- **Concurrent token reuse & incomplete TUS resources:** A single signed upload token can be used concurrently to create multiple incomplete TUS upload resources (`201 Created` with distinct resource IDs) before the object is finalized. Once the first upload finalizes the object, subsequent uploads to the same key fail (`409 The resource already exists`), and application-level completion fencing prevents duplicate publication. Production must still track issued object keys and sweep any incomplete/late-arriving objects after lease expiry.
- **Delete idempotency:** Supabase `DELETE /storage/v1/object/{bucket}/{key}` returns HTTP `400` with `{"statusCode":"404","error":"not_found"}` when a key does not exist (e.g., an aborted or uncreated TUS upload); cleanup treats this as already deleted.
- **Pending check (blocker before production activation):** Live post-expiry rejection after the observed `7200s` (2-hour) token `exp` window was not waited out during this qualification run and remains pending verification before production activation.
