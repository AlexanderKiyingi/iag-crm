# iag-crm

Commercial CRM microservice for the IAG platform — Go/Gin API backend for the Customer Tower.

Registry: [`subrepos.json`](../../../subrepos.json) · Dev port: **4101** · Gateway: **`/api/v1/crm/v1`**

## Stack

- **Go 1.25** + **Gin**
- **Postgres** (`crm_*` tables, `svc_iag_crm` role)
- **Platform JWT** (`aud=iag.crm`) — same pattern as contract-management
- **Next.js** via gateway + CORS (`ALLOWED_ORIGINS`)

## Quick start

```bash
cd services/commercial/crm
cp .env.example .env
go run .
```

With platform stack: `docker compose up crm` from `deploy/` (registers gateway route, auth audience, permissions).

## Next.js integration

Full guide: [docs/FRONTEND_INTEGRATION.md](docs/FRONTEND_INTEGRATION.md) (auth, bootstrap, permissions, route catalog, SSE, OAuth).

Copy [docs/frontend.env.example](docs/frontend.env.example) to your Next.js app as `.env.local`.

Obtain a user token from `POST /api/v1/authentication/oauth/token` (aud includes `iag.gateway`), then:

```ts
import { crmApi } from "./docs/crm-api";
const boot = await crmApi.bootstrap(accessToken);
```

`GET /v1/bootstrap` returns session, RBAC pages/modals, page titles, and API prefix.

## API coverage (29 UI pages)

| Section | Routes |
|---------|--------|
| Platform | `/bootstrap`, `/auth/session`, `/permissions/*`, `/lookups/:kind`, `/notifications`, `/platform/status` |
| Audit | `/audit`, `/audit/:id` |
| Admin (staff) | `/admin/audit`, `/admin/audit-logs`, `/admin/monitoring/*`, `/admin/bridge/sync` |
| Command | `/overview`, `/pipeline/board`, `/accounts`, `/contacts`, `/leads`, `/accounts/duplicates`, `POST /accounts/:id/merge`, `/contacts/duplicates`, `POST /contacts/:id/merge` |
| Sales | `/deals`, `/deals/:id/won`, `/deals/forecast`, `/quotes`, `/quotes/:id/send`, `/quotes/:id/sign`, `/activities`, `/activities/stream` |
| Marketing OS | `/marketing/hub`, `/segments`, `/journeys`, `/personas`, `/events`, `/content/assets`, `/email/sends`, `/social/posts`, `/seo/keywords`, `/marketing/budget`, `/mqls`, `/brand-kit`, `/campaigns`, `/marketing/demand-gen` |
| Engagement | `/tickets`, `/loyalty/*`, `/loyalty/tier-rules` |
| DMS bridge | `/bridge/*`, `/bridge/pending-imports/:id/assign`, `/outlets`, `/outlets/:id/360`, `/export-customers`, `POST /exports/views/:page`, `/exports/jobs/:id`, `/exports/jobs/:id/download` |
| Intelligence | `/insights/summary`, `/insights/signals` (computed from deals/activities/tickets/quotes), `/ai/suggestions[?deal_id=]` (rule-based deal diagnostics), `POST /ai/copilot/chat`, `POST /seo/audit` |

Cross-entity dropdowns in modals map to `GET /v1/lookups/{accounts|contacts|deals|segments|campaigns|journeys|personas|events|outlets|contentLib}`.

## Auth & microservices

- Gateway proxies `/api/v1/crm` → CRM `:4101` (Bearer forwarded)
- Permissions registered at boot (`crm.*` + `audit.*`) when `SERVICE_CLIENT_SECRET` is set
- Handler-level `RequirePerm` on every route; gateway policies for audit/admin/destructive ops
- Row-level scoping: `sales_rep` (group `crm-sales-rep`) sees only rows where `owner` = their email; a blank owner on create is stamped from the token. The other seeded groups (`crm-administrator`, `crm-sales-manager`, `crm-marketing`, `crm-support`, `crm-viewer`) are unscoped — see `models.RoleFromGroups`.
- Controlled vocabularies (`internal/models/vocab.go`): deal stage, lead/ticket/activity/contact status, ticket priority (P1–P4, drives SLA) and channel, 0–100 for score/probability, ISO currency codes. Out-of-vocabulary writes are 400.
- `attrs` PATCH merges (null deletes a key); `attrs: null` clears the map.
- Kafka events on `iag.commercial` when `EVENT_BUS_ENABLED=true` (deal updates, lead convert, bridge sync, tickets)
- DMS outlet link: `crm.outlet.synced` (`dms_ref`, `crm_ref` = the CRM outlet record) goes out when the CRM first copies a DMS outlet, by bridge sync or `dms.outlet.created`; DMS stores it as `dms_outlets.crm_ref`. `POST /admin/bridge/sync?relink=1` re-announces every outlet (run once after enabling the link); DMS ignores repeats
- With `CONSUMER_ENABLED=true` the CRM reads two topics: `iag.commercial` (group `CONSUMER_GROUP_ID`) and `iag.operations` (group `CONSUMER_GROUP_ID.operations`), where DMS publishes `dms.outlet.created`. That event creates the CRM outlet and its pending import at once, without waiting for a manual sync. The operations consumer handles only that type and keeps no dedupe rows (the handler is idempotent)
- DMS/ERP/LIMS integration: bridge streams + stub enrichment on `/outlets/:id/360`, `/export-customers` (extend with live DMS in phase 2)

## Deployment

### Docker (monorepo root context)

```bash
# from repo root
docker build -f services/commercial/crm/Dockerfile -t iag-crm .
```

Compose (`deploy/docker-compose.yml`) uses the same Dockerfile. Gateway waits for CRM health when `READY_PROBE_UPSTREAMS=true`.

### Production checklist

- `ENVIRONMENT=production` (enables strict RBAC — tokens must carry `permissions`)
- `SEED_ON_EMPTY=false`, `SERVICE_CLIENT_SECRET` (min 16 chars)
- `CONSUMER_ENABLED=true`, `EVENT_BUS_ENABLED=true`, upstream URLs (`FINANCE_API_URL`, `DMS_API_URL`, …)
- `AI_API_URL=http://iag-ai-platform.railway.internal:3007` for the copilot. It is not derived from `PUBLIC_API_URL` (the gateway has no ai-platform route); unset in production, the copilot answers `source: "unavailable"` and boot logs a warning. The resolved URL is logged at boot.
- `JOURNEY_RUNNER_INTERVAL=30s` for journey step execution
- `GOOGLE_OAUTH_*` / `MICROSOFT_OAUTH_*` for email + calendar sync
- Explicit `ALLOWED_ORIGINS` (not `*`)
- Migrations apply on boot into `crm.schema_migrations` (full filename versions). Redeploy / restart CRM so `0017_account_required_contacts_quotes_tickets` (and prior `0015_*` / `0016_*`) land; contacts/quotes/tickets require `account_id` with `ON DELETE RESTRICT`.
- See [`docs/PRODUCTION_CHECKLIST.md`](docs/PRODUCTION_CHECKLIST.md) and [`config/.env.production.example`](config/.env.production.example)

### Smoke test

```bash
CRM_SMOKE_TOKEN=<jwt> sh services/commercial/crm/scripts/smoke_test.sh
```

## Environment

See [`.env.example`](.env.example). Every request requires a Bearer JWT with `aud=iag.crm`. Production also requires `ALLOWED_ORIGINS` and `SERVICE_CLIENT_SECRET`.

## Finance credit holds

`FINANCE_CREDIT_HOLD_ENABLED=true` refuses signing a quote and marking a deal won for an account whose Finance customer is on hold (iag.finance events); preparing a quote only shows a warning. A dunning hold always refuses.

An account held **only for being over its credit limit** can still be signed or won when Finance has allowed that one order. With `FINANCE_CREDIT_CHECK_ENABLED=true` (default off) and `FINANCE_API_URL` set, `SignQuote` and `MarkDealWon` ask Finance (`POST /v1/ar/customers/{code}/credit-check`, service token, `source: "crm"`, the quote total or deal amount, `orderRef` = the quote or deal ref, the user's email as `raisedBy`) instead of refusing:

- Finance allows it (an override for that quote/deal ref covers it, or exposure has fallen): it goes ahead.
- Finance refuses: 409 with the usual "over its credit limit" message.
- Finance cannot be reached (or answers an error): 503 "The credit check ... couldn't be done just now ... try again". Fail closed, for credit-limit holds only.

With the check off, or no `FINANCE_API_URL`, behaviour is the refusal described above. A local database error reading the hold still lets the action through (fail open).
