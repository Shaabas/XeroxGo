# XeroxGo checkpoint

- R1.2 independent upload foundation merged in PR #69. P1 durable reference submissions merged in PR #70 at `ccd1f344707f992da5c3e71d19dd06d6801ef6dd`.
- One accepted order per draft. A submission key identifies immutable options, and accepted replays return the original PIN and expiry. Revocation and expiry fence pending work. Acceptance atomically publishes canonical artifacts, reserves paper and creates the order.
- P2 integrates owned source PDF preparation and the customer portal. Original uploads are independent, with a 50,000,000-byte limit per document. Layout and preliminary price are estimates. The checkout uses the accepted server receipt.
- P2 may merge after review without deployment. Subsequent work remains subject to project review. Production activation requires P4 qualification, explicit owner approval and backend-first deployment. The draft feature remains disabled by default. An unavailable draft API gives a recoverable portal error.
