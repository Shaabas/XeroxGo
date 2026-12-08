# XeroxGo checkpoint

- R1.2 independent upload foundation merged in PR #69. P1 durable reference submissions merged in PR #70 at `ccd1f344707f992da5c3e71d19dd06d6801ef6dd`.
- One accepted order per draft. A submission key identifies immutable options, and accepted replays return the original PIN and expiry. Revocation and expiry fence pending work. Acceptance atomically publishes canonical artifacts, reserves paper and creates the order.
- P2 integrates owned source PDF preparation and the customer portal. Original uploads are independent, with a 50,000,000-byte limit per document. Layout and preliminary price are estimates. The checkout uses the accepted server receipt.
- P2 merged in PR #71 at `ecd87938b946d5e04543c4cacafe66114132478a` without deployment. Production activation requires P4 qualification, explicit owner approval and backend-first deployment. The draft feature remains disabled by default. An unavailable draft API gives a recoverable portal error.

## Outstanding work

- **P3** — Implemented on the review branch. Customer tracking reads persisted order state, document totals, recorded progress and faults in one database snapshot. Checkout polling is single-flight and PIN expiry is tracked separately. Admin order searches ignore superseded results. Attendant mutations require verified state and refresh after the mutation before allowing another action. The local frontend and Chromium regressions cover the updated portal paths.
- **Release preparation** — Track the backend-first cutover sequence, staging smoke tests for portal-to-print, rollback criteria, and retirement of the old backend routes after the old portal is retired.
- **P4** — Qualify the full workflow in staging before activation. Signed upload blockers remain open: verify that Supabase rejects both TUS POST and PATCH after the observed two-hour token expiry; verify what happens when two resources created with the same token race to finalize; characterize replay abuse and incomplete resource retention and establish appropriate rate limits; and verify late-arriving objects are reconciled after the recorded provider authorization horizon without touching active orders or conversions. Signed grants cannot be assumed to be single-use or individually revocable. See [R1.2 activation gates](docs/r1-2-durable-independent-uploads.md).
