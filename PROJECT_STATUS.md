# XeroxGo checkpoint

- R1.2 independent upload foundation merged in PR #69. P1 durable reference submissions merged in PR #70 at `ccd1f344707f992da5c3e71d19dd06d6801ef6dd`.
- One accepted order per draft. A submission key identifies immutable options, and accepted replays return the original PIN and expiry. Revocation and expiry fence pending work. Acceptance atomically publishes canonical artifacts, reserves paper and creates the order.
- P2 integrates owned source PDF preparation and the customer portal. Original uploads are independent, with a 50,000,000-byte limit per document. Layout and preliminary price are estimates. The checkout uses the accepted server receipt.
- P2 merged in PR #71 at `ecd87938b946d5e04543c4cacafe66114132478a` without deployment. Production activation requires P4 qualification, explicit owner approval and backend-first deployment. The draft feature remains disabled by default. An unavailable draft API gives a recoverable portal error.

## Outstanding work

- **P3** — Merged in PR #72 at `871a9bd2f04450459ca302a379581d050f8a356e`. Customer tracking reads persisted order state, document totals, recorded progress and faults in one database snapshot. Checkout polling is single-flight and PIN expiry is tracked separately. Admin order searches ignore superseded results. Attendant mutations require verified state and refresh after the mutation before allowing another action. The local frontend and Chromium regressions cover the updated portal paths.
- **Release preparation** — Track the backend-first cutover sequence, staging smoke tests for portal-to-print, rollback criteria, and retirement of the old backend routes after the old portal is retired.
- **P4.1a** — Live: two incomplete TUS resources from one grant, concurrent finalization of those exact resources (204/409), winner checksum verified, same-grant overwrite rejected, exact completed-key cleanup verified.
- **P4.1b** — Live pre-expiry POST/PATCH controls succeeded and left the original resource incomplete at offset 32. The follow-up is pending after **2026-12-08 12:25:02 UTC**. Short-window resumability was observed; full retention and reclamation are unverified. See [sanitized P4.1 evidence](docs/qualification/p4.1-signed-upload.md).
- **Outstanding activation gates** — Verify real post-expiry POST/PATCH rejection, qualify incomplete-resource lifetime and hosted late-arrival reconciliation, and review replay mitigation and rate limits with the owner. No retention or rate limit changes are approved at this checkpoint. P4 qualification and explicit activation approval remain required.
