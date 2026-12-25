# Northfork golden-record service

Ingests member exports and claims, keeps every version as evidence, and serves one golden record per member. Go and Postgres. **All data is synthetic.**

Live demo: <https://northfork-golden-record.onrender.com> ([health](https://northfork-golden-record.onrender.com/healthz), [readiness](https://northfork-golden-record.onrender.com/readyz), [status](https://northfork-golden-record.onrender.com/admin/status)). It sleeps when idle, so the first load can take a minute.

## Run it

```sh
docker compose up --build        # http://localhost:8080, seeded with data/
A='Authorization: Bearer local-admin-key-0123456789'
G='Authorization: Bearer local-agent-key-0123456789'

curl -H "$A" localhost:8080/admin/status
curl -H "$A" --data-binary @data/members_page_1.json localhost:8080/v1/ingest/members   # replay: stored 0, replayed 50
curl -H "$G" localhost:8080/v1/members/search -d '{"care_manager":"Farouk S.","gap":"BCS-E","limit":10}'
curl -H "$G" localhost:8080/v1/members/lookup -d '{"source_id":"SYN-M-946965"}'
```

Deploy: `render.yaml` runs a free demo on Render with generated keys. **The demo keeps Postgres inside the container (`Dockerfile.demo`), so its storage is temporary:** a restart loses anything ingested and reloads the synthetic exports. For anything real, use `Dockerfile` with a managed Postgres.

Tests: `TEST_DATABASE_URL='postgres://app:...@localhost:5432/golden?sslmode=disable' go test -race ./...` Use a non-superuser role; without the variable, database tests are skipped.

| Setting | Meaning |
|---|---|
| `DATABASE_URL` | Postgres. The role must not be a superuser, because superusers bypass row-level security. |
| `API_KEYS` | `tenant:admin\|agent\|export:key`, comma-separated. The key decides the tenant; nothing in a request can. |
| `ADMIN_KEY`, `AGENT_KEY`, `OTHER_TENANT_KEY` | Used only when `API_KEYS` is unset: keys for tenant `northfork` (admin, agent) and a second tenant, `other-aco`, to check isolation. |
| `SMS_EXPORT_ENABLED`, `EXPORT_TOKEN_SECRET`, `EXPORT_KEY` | Export switch, off by default; the secret behind the tokens; and an optional vendor key that opens the export and nothing else. |
| `PUBLIC_STATUS_TENANT` | Optional, off by default. Opens `/admin/status` (counts only) for one tenant without a key. The synthetic demo sets it; real data should not. |
| `SEED_TENANT` | Optional. Loads `data/` for that tenant at startup. |

## API

| Endpoint | Role | Purpose |
|---|---|---|
| `GET /healthz`, `/readyz`, `/metrics` | open | Liveness, database readiness, counters |
| `POST /v1/ingest/members`, `/v1/ingest/claims` | admin | One export page, exactly as the source returns it. `X-Source` defaults to `veridian` |
| `POST /v1/members/search` | agent | Queue, filtered by `care_manager`, `gap`, `queue_status` |
| `POST /v1/members/lookup` | agent | One member, by `id` or `source_id` |
| `POST /v1/exports/sms` | export | Vendor SMS file (CSV). Needs `SMS_EXPORT_ENABLED=true` |
| `GET /admin/exports` | admin | Audit of export runs: counts and file hash, no member data |
| `GET /admin/status` | admin | Counts and last ingest run, as a page or JSON. Opens in a browser: any username, key as password |
| `GET /admin/duplicates`, `/dead-letters`, `/audit` | admin | Steward candidates, quarantined records, change history |

Lookups are POST so identifiers stay out of URLs. Logs hold route patterns, counts and run IDs only.

## How merging works

- **Idempotency key:** tenant + source + member ID + hash of the payload and its snapshot date. A replay stores nothing and bumps no version.
- **Order:** the golden record is recomputed from all evidence for that member, sorted by event time, so late files cannot overwrite newer values. Blanks never overwrite values.
- **Event time:** `updated` for demographics, else the export's snapshot date; `last_contact_at` for contact outcomes.
- **Safety flags are sticky:** any opt-out or deceased flag, in any version, excludes the member for good.
- **Queue order:** callable members first; within those, open BCS-E gaps, then risk, then longest since contact.

## SMS export

```sh
curl -X POST -H 'Authorization: Bearer local-export-key-0123456789' localhost:8080/v1/exports/sms
```

- **Contents:** the five fields compliance approved: `token`, `first_name`, `phone`, `preferred_language`, `template_code`. No member ID or gap, because a gap reveals health information. First name is blank on a shared phone.
- **Token:** keyed to the whole file, so the same data gives the same token, but tokens cannot be linked across different exports.
- **Repeatable:** one row per phone, sorted, with no timestamps. The same data gives the same bytes; `X-Content-SHA256` lets the vendor check.
- **A text reaches a phone, not a person,** so a number shared with any opted-out or deceased member is suppressed for everyone on it.
- **Rollback:** set `SMS_EXPORT_ENABLED` to anything but `true`. Other endpoints are unaffected.

With the bundled data, 112 members give 37 rows:

| Left out | Members |
|---|---|
| Opted out / deceased | 11 / 3 |
| Blank opt-out, so consent unknown | 21 |
| Phone unusable or reported wrong | 19 |
| Phone shared with an excluded member | 12 |
| Second member on a phone already listed | 9 |

Each member is counted once, by the first reason that applies. Files already sent cannot be recalled: the vendor needs a fresh file before each send to honour new opt-outs.

## Data issues found

| Issue | Count | Handling |
|---|---|---|
| No Medicare ID, full date of birth or `updated` field | all | The kickoff merge rule cannot run on this feed, so nothing merges across IDs |
| Same name, different birth year and phone | 4 pairs | Kept separate, listed for stewards |
| Opt-out spelled `Y`, `yes`, `TRUE`, `1` | 11 opted out | Excluded |
| Opt-out blank | 22 | Callable, flagged `opt_out_unknown` |
| Deceased / pending enrolment | 3 / 2 | Excluded / flagged |
| Unusable phone | 5 | `needs_phone` |
| Last outcome was `wrong_number` | 24 | `needs_phone`, not called again until corrected |
| Timestamps with UTC offsets | 22 | Compared in UTC |
| Contact time after the snapshot | 2 | Flagged; cannot win a merge |
| BCS-E gap on a male or over-74 member | 26 | Gap kept, flagged for review, no BCS-E priority |
| A1C lab claim against an open GSD gap | 1 | Gap marked pending, not closed |

## Assumptions

- The feed has no tenant, so tenant comes from the API key.
- Blank opt-out means no preference recorded. An unreadable non-blank value fails closed and excludes the member.
- A claim proves a service happened, not that the measure is met.
- The same ID from two sources is not proof of the same person, so each source keeps its own record until a steward decides.
- Correcting a wrong opt-out needs a steward action, which is not built yet.

## Cut

- Automatic cross-source merging and the steward merge/override action: this feed has no field strong enough to merge on.
- SSO, session timeouts and per-user audit. API keys stand in; these are required before real PHI.
- Read-access audit, evidence retention jobs, dead-letter replay endpoint, and the queue in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).
- `data/` holds the provided exports, re-indented but otherwise unchanged.
