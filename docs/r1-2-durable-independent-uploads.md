# R1.2: Durable Independent Upload Foundation

## Summary

Implements durable anonymous draft ownership, independent document admission, server-side signed direct TUS upload grants (`xeroxgo-documents` bucket, `drafts/<draft-id>/<document-id>/<attempt-id>/source`), lease-fenced bounded SHA-256 verification, and retention/cleanup integration without modifying the existing customer portal workflow or order/conversion/PIN/payment flows.

## Outstanding Production Activation Gates

Before enabling the independent upload workflow for customers in production:

1. **Live provider rejection after signed token expiry:** Verify in a live environment that Supabase Storage rejects `POST`/`PATCH` requests using a signed upload token after its observed `7200s` (2-hour) `exp` window elapses.
2. **Competing finalization of previously created TUS resources:** Confirm live behavior when two incomplete TUS upload resources created concurrently from one signed token both attempt finalization (`PATCH` to completion).
3. **Replay-related storage abuse and incomplete-resource lifetime:** Signed upload tokens are **not** assumed to be single-use or individually revocable; account for incomplete TUS upload resource retention/expiration and rate-limiting before customer activation.
4. **Durable late-arrival reconciliation:** Verify in hosted staging/production that `runDocumentCleanupPhase` (`draft_upload_attempts` + `drafts/` prefix reconciliation) sweeps late-arriving objects after `provider_auth_expires_at_ns` without disturbing active orders or conversions.
