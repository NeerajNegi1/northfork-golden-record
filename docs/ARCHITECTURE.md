# Scaling to 5M records per tenant

**Today:** each page is ingested in one Postgres transaction. That suits 54,000 members, not 5M records.

**Queue.** The API would validate a page, write it to object storage, enqueue a pointer and return `202` with a run ID. Messages carry no PHI. Partition by `hash(tenant, source, member ID)`, so one member's updates stay on one worker, replacing today's per-tenant lock. Per-tenant quotas stop one large re-export starving others.

**Retries.** Delivery is at-least-once, which is safe because the idempotency key turns repeats into no-ops. Transient failures (timeouts, deadlocks, 429s) retry with exponential backoff and jitter, up to five times.

**Dead-letter queue.** Malformed records skip retries and go straight there; transient failures go after the last retry. Entries hold a reason code and a pointer, are tenant-scoped, alert on rate, and can be replayed after a fix.

**Backpressure.** Workers pull with bounded prefetch and batch with `COPY`. When queue age or database latency passes a limit, workers slow down and ingest returns `429` with `Retry-After`. Reads use a replica, so ingest cannot starve care managers. The source allows 3 requests/second at 50 records each, so 5M records need over nine hours: ask Veridian for a bulk export.

**Store.** Postgres gives transactions, unique constraints and row-level security, which matter most when a wrong merge is reportable. It gives up easy horizontal writes and strong fuzzy search. I would hash-partition by tenant, keep recent evidence hot and archive the rest. Refolding reads a member's whole history, so long histories need checkpoints. If steward matching needs fuzzy search, add OpenSearch as a rebuildable index, never the source of truth. Offset paging would become keyset paging.
