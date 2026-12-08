# XeroxGo engineering rules

- Cloud owns conversion, A4 normalization/imposition, authoritative pricing, orders and dispatch. The Pi executes canonical print jobs through CUPS/IPP and keeps durable SQLite state.
- Keep one implementation per responsibility. Prefer small, independently testable PRs. Do not add compatibility paths, legacy migrations or fallback APIs without explicit approval.
- Keep order-wide semantics for multiple documents. Preserve payment idempotency, paper reservation, dispatch deduplication, fault barriers and physical output uncertainty. Never retry a print when output may already have occurred.
- Preserve the existing mobile portal design. Demo checkout is XeroxGo-hosted at `/pay/{token}`, with no real payment integration.
- Start features from approved `origin/main`. Verify the actual pushed diff and local checks. Merging and deploying require explicit project owner approval. Preserve unrelated files and worktrees.
- Keep GitHub CI, automatic deployments and independent upload activation disabled during this rollout. Hosted database changes require explicit authorization.
