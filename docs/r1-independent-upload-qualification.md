# R1: Independent Document Upload Qualification Findings

## Verdict

Direct signed resumable browser uploads via `tus-js-client` (`4.3.1` pinned) work against XeroxGo's hosted Supabase Storage (`xeroxgo-documents` private bucket) and provide a viable foundation for Option B.

## Verified Protocol & Endpoint Details

1. **Backend signing endpoint:** `POST {XEROXGO_STORAGE_URL}/storage/v1/object/upload/sign/{bucket}/{object_key}`
   - Authenticated server-side with `apikey: {XEROXGO_STORAGE_SECRET_KEY}` (never exposed to the browser).
   - **Important:** Supabase's Fastify server rejects empty request bodies when `Content-Type: application/json` is set (`400 InvalidRequest: Body cannot be empty when content-type is set to 'application/json'`). Sending `{}` succeeds with `200 OK` and returns `{ url, token }`.
   - The returned JWT (`HS512`) embeds `url: "{bucket}/{object_key}"`, `upsert: false`, `scope: "upload"`, `iat`, and `exp` (`exp - iat = 7200s` / 2 hours observed).
2. **Browser direct TUS endpoint:** `https://<project-ref>.storage.supabase.co/storage/v1/upload/resumable/sign`
   - **Important:** `/storage/v1/upload/resumable` (without `/sign`) expects a user JWT in `Authorization: Bearer ...` and rejects `x-signature`-only requests with `400 {"statusCode":"403","code":"AccessDenied","error":"Unauthorized","message":"Invalid Compact JWS"}`.
   - `/storage/v1/upload/resumable/sign` accepts `x-signature: <token>` + `x-upsert: false`, `chunkSize: 6 * 1024 * 1024` (6 MiB), and `Tus-Resumable: 1.0.0` with browser CORS working from `http://127.0.0.1:<port>`.
3. **Dependency version:** `tus-js-client@4.3.1` (exact pin in `frontend/package.json`).

## Live Qualification Results (`xeroxgo-documents`, `qualification/r1/<run-id>/`)

| Check | Result | Observed Status / Notes |
| --- | --- | --- |
| `49,999,999` bytes upload + backend SHA-256 | Pass | `201`/`204` TUS, `200` `/qualify/complete` (178.9s–191.8s) |
| `50,000,000` bytes upload + backend SHA-256 | Pass | `201`/`204` TUS, `200` `/qualify/complete` (181.8s–232.2s) |
| `50,000,001` bytes admission + storage enforcement | Pass | App `/qualify/sign` -> `413`; Supabase TUS `POST` -> `413 Maximum size exceeded` |
| Three 40 MB docs (max 2 simultaneous) | Pass | All 3 uploaded & SHA-256 verified (`528.1s` total) |
| Interrupted upload resumption (15 MiB, 6 MiB chunks) | Pass | Interrupted at confirmed `6,291,456` bytes (`201`), resumed via `findPreviousUploads()` to `15,728,640` bytes, `200` `/qualify/complete` |
| Browser CORS (`127.0.0.1` -> `*.storage.supabase.co`) | Pass | Preflight and TUS `POST`/`PATCH`/`HEAD` succeeded in headless Chrome |
| Missing / invalid / wrong-path `x-signature` | Pass | All three rejected by Supabase with HTTP `400` |
| Client `x-upsert: true` overwrite attempt | Pass | Rejected by Supabase with HTTP `409 The resource already exists`; original `1024`-byte object preserved |
| Duplicate completion | Pass | Rejected by harness with `409 Conflict` |
| Cross-draft completion | Pass | Rejected by harness with `403 Forbidden` |
| Revoked authorization completion | Pass | Rejected by harness with `403 Forbidden` |
| Size / SHA-256 mismatch completion | Pass | Rejected by harness with `422 Unprocessable Entity` |
| Storage cleanup & zero remaining check | Pass | All test objects deleted (`remaining_count: 0`) |

## Overwrite, Replay, Cleanup & Expiry Behavior

- **Overwrite:** Even when a client forces `x-upsert: true`, the signed token's embedded `"upsert": false` claim causes Supabase to reject overwriting an existing object (`409 The resource already exists`).
- **Delete idempotency:** Supabase `DELETE /storage/v1/object/{bucket}/{key}` returns HTTP `400` with `{"statusCode":"404","error":"not_found"}` when a key does not exist (e.g., an aborted or uncreated TUS upload); cleanup treats this as already deleted.
- **Token expiry (pending qualification blocker before production activation):** Observed signed upload tokens have a 2-hour (`7200s`) `exp` window. Live expiry rejection after `exp` was not waited out during this development run and remains a required verification before production activation.
- **Late-arriving / incomplete TUS resources:** An issued signed token remains valid for up to its `exp` window even if the application revokes the draft, so production must (1) reject completion in the application layer (verified here) and (2) reconcile/sweep any late-arriving objects under the upload prefix after lease expiry.
