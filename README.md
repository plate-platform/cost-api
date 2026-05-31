# cost-api

Plate AI cost ledger and dashboard API. Implements the design in
[`~/.claude/plans/plate-cost-dashboard-transient-cloud.md`](../../../../.claude/plans/plate-cost-dashboard-transient-cloud.md).

Port: **8090**

## What's in this repo today (Phase 1)

- `POST /api/v1/usage/events` — service-to-service event ingest with idempotent insert (§10.2), pricing lookup (§9.4), linear cost calc (§11), and pricing-snapshot capture (§9.5).
- `GET /api/v1/admin/backfill-status` — returns `historical_backfill_status` for the launch banner (§17.4).
- `GET /health` — open health check.
- Migrations for all four tables: `ai_usage_events`, `ai_model_pricing`, `cost_admin_state` (seeded with `historical_backfill_status='complete'` for greenfield deployments — flip back to `'not_started'` before running the Plate-internal backfill path), `cost_reconciliation_reports`.
- Race-safe pricing-row creation with Postgres advisory lock (§9.3).
- Unit tests for the calculator and the advisory-lock key hash.

## What's coming (later phases)

| Phase | Status | Deliverables |
|---|---|---|
| 1 | ✅ | Cost ledger foundation: schema, pricing lookup, calculator, idempotent ingest. |
| 2 | ✅ | TS helper in `ai-chat-api` + Go helper in Assure + instrumentation. Helper rejects unknown providers / ollama, accepts unknown models. Startup validators (PLATE_ENV, BYOK + PLATE_CUSTOMER_ID, PLATE_INTERNAL_DEPLOYMENT). |
| 3 | ✅ | `GET /cost/*` read endpoints, `/admin/unpriced-events`, plate-auth-common JWT, per-endpoint auth matrix per §12.3. |
| 4 | ✅ | Global `cost-mfe` (port 3008) + Assure embedded widget + dashboard banners. |
| 5 | ✅ | Backfill of `TestRun.token_usage`, `recompute-pricing` CLI, deprecation notice on `/api/v1/cost-metrics`. (agents-factory backfill deferred — see notes below.) |
| 6 | ✅ | Monthly reconciliation: `reconciliation-report` CLI, `cost_reconciliation_reports` UPSERT, `GET /api/v1/admin/reconciliation` admin view. |
| 7 | ✅ | Gateway consolidation: `POST /api/completion` on ai-chat-api + Go `aichatclient` in Assure. Opt-in via `Execution.UseAIChatGateway`. |

## Phase 5 migration workflow

> **Only run this if you have pre-cost-api Assure usage to import.** Greenfield
> customer deployments ship cost-api alongside everything else — there's no
> historical Assure data to migrate, and `historical_backfill_status` is
> seeded `'complete'` by the initial migration so the launch banner stays
> hidden. The workflow below is for Plate-internal Assure deployments that
> pre-date cost-api.

Run from the cost-api directory (or wherever the binaries built):

```bash
# 0. Flip historical_backfill_status back to 'not_started' so the launch
#    banner reappears while the migration is in progress, signalling
#    operators that the ledger is incomplete until validation passes.
psql "$POSTGRES_DSN" -c "
UPDATE cost_admin_state
   SET value='not_started', updated_by='<your-name>', updated_at=now()
 WHERE key='historical_backfill_status';"

# 1. Dry-run the Assure backfill first — counts rows + maps without writing.
go run ./cmd/backfill-assure \
  --source-dsn="$ASSURE_POSTGRES_DSN" \
  --cost-dsn="$POSTGRES_DSN" \
  --environment=prod \
  --customer-id=acme-corp \
  --dry-run

# Expected output: ──── BACKFILL SUMMARY ──── with scanned/mapped counts.
# Compare `mapped` against the row count returned by the legacy
# /api/v1/cost-metrics endpoint (without any project filter) — they should
# match within a small delta (rows with token_usage=null get skipped here).

# 2. Apply the backfill. Sets historical_backfill_status='in_progress' and
#    inserts idempotently via UUIDv5 over (assure_legacy, test_run_id).
go run ./cmd/backfill-assure \
  --source-dsn="$ASSURE_POSTGRES_DSN" \
  --cost-dsn="$POSTGRES_DSN" \
  --environment=prod \
  --customer-id=acme-corp

# 3. Validate the migration. Plan §21 Phase 5 exit criterion:
#    SUM(total_cost_usd) WHERE usage_source='backfilled' must match the
#    legacy /api/v1/cost-metrics totals within rounding.
psql "$POSTGRES_DSN" -c "
SELECT environment,
       COUNT(*) AS events,
       SUM(total_cost_usd) AS backfilled_cost_usd
FROM ai_usage_events
WHERE usage_source='backfilled'
GROUP BY environment;"

# 4. After validation passes, flip historical_backfill_status back to
#    'complete' so the dashboard launch banner disappears again.
psql "$POSTGRES_DSN" -c "
UPDATE cost_admin_state
   SET value='complete', updated_by='<your-name>', updated_at=now()
 WHERE key='historical_backfill_status';"
```

## Recompute pricing for missing-pricing events

After an operator adds a pricing row to `ai_model_pricing` (live capture is
already producing events with `pricing_status='missing_pricing'` until they
do), backfill the cost on those events:

```bash
go run ./cmd/recompute-pricing \
  --cost-dsn="$POSTGRES_DSN" \
  --provider=anthropic \
  --model=claude-sonnet-4-6 \
  --from=2026-05-01T00:00:00Z \
  --to=2026-06-01T00:00:00Z \
  --dry-run

# Then re-run without --dry-run to apply.
```

The CLI updates `pricing_status` (and the cost columns) but **never**
touches `usage_source` — tokens came from real-time `provider_usage`; only
pricing was delayed. Idempotent: rerunning after success is a no-op.

## Deprecation notice on assure-api `/api/v1/cost-metrics`

As of Phase 5, the legacy endpoint sends RFC 9745 deprecation headers
(`Deprecation: true`, `Sunset`, `Link`, `Warning`) and logs a per-call
warning. The endpoint continues to function for one release so existing UI
keeps working; consumers should migrate to the proxy endpoint
(`/api/v1/cost/runs/{run_id}`) on assure-api, which forwards to cost-api.

## Phase 6 monthly reconciliation

Each month-end, run the reporter for the just-closed month. The CLI sums
the §19.1 filter (`payer='plate_managed' AND usage_source='provider_usage'
AND pricing_status='priced'`) per (provider, model), matches each against
the corresponding provider invoice row, and UPSERTs one row per (month,
provider, model) into `cost_reconciliation_reports`.

```bash
# 1. Export provider invoice amounts as CSV. Required columns:
#      provider,model,amount_usd
#
#    Example invoices-2026-05.csv:
#      provider,model,amount_usd
#      anthropic,claude-sonnet-4-6,1234.56
#      openai,gpt-4-turbo,789.10
#      google,gemini-2.0-flash,123.45
#
#    (Provider consoles export this directly; for multi-region accounts
#    you can sum by SKU before importing.)

# 2. Dry-run — see what would be written, no DB changes.
go run ./cmd/reconciliation-report \
  --cost-dsn="$POSTGRES_DSN" \
  --month=2026-05 \
  --invoices=./invoices-2026-05.csv \
  --dry-run

# Output: per-row variance + headline status counts (ok / investigate / pending_invoice).

# 3. Apply. Re-runnable; UPSERTs by (report_month, provider, model).
go run ./cmd/reconciliation-report \
  --cost-dsn="$POSTGRES_DSN" \
  --month=2026-05 \
  --invoices=./invoices-2026-05.csv

# 4. Review via the admin endpoint (platform-admin JWT required, plan §12.3):
curl -H "Authorization: Bearer $ADMIN_JWT" \
  "http://localhost:8090/api/v1/admin/reconciliation?from_month=2026-05&to_month=2026-05"

# Filter for investigate-only:
curl -H "Authorization: Bearer $ADMIN_JWT" \
  "http://localhost:8090/api/v1/admin/reconciliation?status=investigate"
```

**Variance threshold** defaults to ±5% per plan §19.2. Override with
`--variance-threshold=3.0` for tighter rolling windows. Anything outside the
threshold lands as `variance_status='investigate'` for finance follow-up.

**Sign convention:** `variance_pct = (plate_total - invoice) / max(|invoice|, $0.01) × 100`.
Negative means Plate's ledger is LOWER than the invoice (events lost,
queue-on-restart drops, attribution misses). Positive means HIGHER (pricing
drift, retry double-counting). Both directions trigger investigate at the
same threshold magnitude.

**`pending_invoice` rows** are (provider, model) pairs that had Plate-side
activity but no matching CSV row. Re-run the reporter after the invoice
arrives; the UPSERT updates that row in place.

**Independence from `historical_backfill_status` (plan §17.4):** the §19.1
filter explicitly excludes `usage_source='backfilled'` so the launch banner
state has no effect on reconciliation accuracy. Reconciliation can fail or
pass without any banner flip, and the banner can stay 'in_progress' forever
without distorting any month's variance.

## Phase 7 gateway consolidation (opt-in cutover)

Plan §8.3. Routes Assure's AI calls through `ai-chat-api`'s
`POST /api/completion` endpoint instead of hitting providers directly, so
that credentials, model routing, and cost reporting all flow through one
chokepoint. Required before any future budget-enforcement or
model-downgrade policy (which is itself out of scope here).

**Defaults to OFF** so existing deployments keep their current behavior.
Flip per environment once you've verified the gateway path produces the
same results as the legacy direct-provider path.

```bash
# 1. Configure ai-chat-api with an S2S token allowlist (comma-separated).
#    Without this, /api/completion returns 401 to all callers.
export COMPLETION_S2S_TOKENS="assure-prod-abc123,agents-factory-prod-def456"
# Restart ai-chat-api.

# 2. Point Assure at ai-chat-api and give it a matching token.
export AI_CHAT_API_URL="http://ai-chat-api:3010"
export AI_CHAT_API_S2S_TOKEN="assure-prod-abc123"

# 3. Flip the feature flag on Assure to start routing.
export USE_AI_CHAT_GATEWAY=true
# (Or in config.yaml: execution.use_ai_chat_gateway: true)

# 4. Restart Assure. callAIWithUsage now delegates to ai-chat-api;
#    Assure's own costreporter.Report() is skipped for those calls so
#    ai-chat-api's CostReporter doesn't double-count.
```

**What you can verify post-cutover:**

```bash
# (a) ai-chat-api's /admin/stats now shows /completion traffic alongside /chat:
curl -H "Authorization: Bearer $ADMIN_TOKEN" http://ai-chat-api:3010/api/admin/stats | jq '.global, .costReporter'

# (b) cost-api keeps receiving events, but with source_system='ai_chat_api'
#     instead of 'assure_api' for Assure-originated calls:
psql "$POSTGRES_DSN" -c "
SELECT source_system, component, COUNT(*) AS events, SUM(total_cost_usd) AS cost
FROM ai_usage_events
WHERE created_at > now() - interval '1 hour'
GROUP BY source_system, component;"

# (c) The attribution still works — the gateway honors the component +
#     submodule + project_id + run_id Assure passes in the request body.
```

**Rollback** is the inverse: unset `USE_AI_CHAT_GATEWAY` (or set to `false`)
and restart Assure. The direct-provider path is preserved unchanged.

## Run locally

```bash
# 1. Start Postgres (any way you like):
docker run -d --name cost-pg -p 5432:5432 \
  -e POSTGRES_USER=cost -e POSTGRES_PASSWORD=cost -e POSTGRES_DB=cost \
  postgres:16

# 2. Build:
go build -o cost-api .

# 3. Run:
export POSTGRES_DSN="postgres://cost:cost@localhost:5432/cost?sslmode=disable"
export COST_API_S2S_TOKENS="dev-token-abc"
./cost-api serve
# → migrations applied
# → cost-api started on port 8090
```

## Smoke test

```bash
# Health (no auth):
curl http://localhost:8090/health

# Backfill status (requires S2S):
curl -H "Authorization: Bearer dev-token-abc" \
  http://localhost:8090/api/v1/admin/backfill-status

# Add a pricing row by direct SQL (admin endpoint comes in Phase 3):
psql "$POSTGRES_DSN" -c "
INSERT INTO ai_model_pricing
  (provider, model, customer_id, input_price_per_1m_tokens, output_price_per_1m_tokens, effective_from)
VALUES
  ('anthropic', 'claude-sonnet-4-6', NULL, 3.00, 15.00, '2026-01-01');"

# Post a usage event:
curl -X POST http://localhost:8090/api/v1/usage/events \
  -H "Authorization: Bearer dev-token-abc" \
  -H "Content-Type: application/json" \
  -d '{
    "event_id": "evt_smoke_001",
    "schema_version": "1.0",
    "environment": "dev",
    "component": "chat",
    "submodule": "assistant",
    "provider": "anthropic",
    "model": "claude-sonnet-4-6",
    "payer": "plate_managed",
    "credential_source": "plate_env_key",
    "input_tokens": 2400,
    "output_tokens": 650,
    "usage_source": "provider_usage",
    "status": "success"
  }'
# → {"id":"...","event_id":"evt_smoke_001","total_cost_usd":0.01695,...,"duplicate":false}

# Replay (idempotent):
# Same curl again → "duplicate": true, same id and cost
```

## Environment variables

| Var | Purpose | Default |
|---|---|---|
| `POSTGRES_DSN` / `DATABASE_URL` | Postgres connection string | (required) |
| `COST_API_S2S_TOKENS` | Comma-separated bearer tokens for S2S callers | (none — all S2S endpoints 401) |
| `COST_API_ADMIN_ROLE` | Role claim required on direct UI calls (Phase 3) | `platform-admin` |
| `AUTH_*` | OIDC/HMAC config consumed by plate-auth-common (Phase 3) | — |

## Tests

```bash
go test ./...
```

Phase 1 covers the calculator math (`internal/calculator`) and the pricing
advisory-lock key hash (`internal/pricing`). Tests requiring a live DB will be
added with the `_integration` build tag in Phase 3.
