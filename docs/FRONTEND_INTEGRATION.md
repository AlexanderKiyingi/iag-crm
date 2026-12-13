# CRM Frontend Integration Guide

Comprehensive guide for connecting a **Next.js** app to the CRM backend.
Covers auth, bootstrap, permissions, the full route catalog, SSE activity
stream, OAuth integrations, and the reference TypeScript client.

For deployment see [PRODUCTION_CHECKLIST.md](./PRODUCTION_CHECKLIST.md).
Reference client: [crm-api.ts](./crm-api.ts).

---

## 1. Authentication

CRM runs in **platform Bearer+aud mode** (hard cutover — no gateway header
trust). Every request — except health probes and OAuth callbacks — requires:

```
Authorization: Bearer <jwt>
```

The JWT must carry `aud=iag.crm`. CRM verifies signatures locally against
the auth service's JWKS.

Production enables **strict RBAC**: tokens without a `permissions` array are
denied even when authenticated.

### Two-hop audience (gateway + CRM)

1. **Gateway** verifies `aud=iag.gateway`.
2. Gateway forwards `Authorization` verbatim.
3. **CRM** re-verifies with `aud=iag.crm`.

### Token acquisition

```
POST /api/v1/authentication/oauth/token
  grant_type=password | refresh_token
→ access_token, refresh_token
```

**Frontend responsibilities:**
- Keep `access_token` in memory; refresh ~1 minute before expiry.
- On 401, attempt refresh; on second 401, redirect to login.
- On 403, hide the UI control.

### Common 401 / 403 causes

1. Token expired.
2. `aud` missing `iag.crm` or `iag.gateway`.
3. Missing **`platform.access_crm`** at gateway.
4. Missing module permission (e.g. `accounts.read` for bootstrap).
5. Strict RBAC: empty `permissions` in JWT.

---

## 2. Base URLs

| Environment | API base |
|---|---|
| Local direct | `http://localhost:4101/v1` |
| Local via gateway | `http://localhost:8080/api/v1/crm/v1` |
| Production | `https://iag-api-gateway-production.up.railway.app/api/v1/crm/v1` |

**Always go through the gateway in non-local environments.**

### Required frontend env vars

Copy [frontend.env.example](./frontend.env.example) to your Next.js app as
`.env.local` (local) or platform secrets (production).

```env
# Local (via gateway)
NEXT_PUBLIC_CRM_API_URL=http://localhost:8080/api/v1/crm/v1
NEXT_PUBLIC_AUTH_API_URL=http://localhost:8080/api/v1/authentication
NEXT_PUBLIC_GATEWAY_ORIGIN=http://localhost:8080
```

```env
# Production (Railway, via gateway)
NEXT_PUBLIC_CRM_API_URL=https://iag-api-gateway-production.up.railway.app/api/v1/crm/v1
NEXT_PUBLIC_AUTH_API_URL=https://iag-api-gateway-production.up.railway.app/api/v1/authentication
NEXT_PUBLIC_GATEWAY_ORIGIN=https://iag-api-gateway-production.up.railway.app
```

### CORS

Set `ALLOWED_ORIGINS` to include your Next.js origin. Auth uses Bearer
header — no cookies required by CRM.

---

## 3. Permission Model

CRM uses **short verb codenames**: `{module}.{action}` across 26 modules.

### 3.1 Modules (examples)

| Module | Examples |
|---|---|
| `accounts` | `accounts.read`, `accounts.create`, `accounts.update`, `accounts.delete` |
| `contacts` | `contacts.read`, … |
| `leads` | `leads.read`, `leads.create`, … |
| `deals` | `deals.read`, `deals.update`, … |
| `quotes` | `quotes.read`, `quotes.create`, … |
| `campaigns` | `campaigns.read`, … |
| `journeys` | `journeys.read`, … |
| `admin` | `admin.read`, … |

**Full catalogue:** [internal/models/permissions.go](../internal/models/permissions.go)
(26 modules × create/read/update/delete).

### 3.2 Built-in roles (UI mapping)

Roles are derived from platform groups in JWT claims and mapped to page/modal
visibility in bootstrap:

| Platform group | CRM role | Typical access |
|---|---|---|
| `superadmin` / `admin` | `admin` | All modules |
| `staff` / `manager` | `manager` | Sales + marketing write |
| `user` | `sales_rep` | Own-pipeline scoping |
| default | `viewer` | Read-only |

**Role source:** [internal/models/rbac.go](../internal/models/rbac.go)

### 3.3 Gateway service gate

Every proxied CRM route also requires **`platform.access_crm`**.

Superusers bypass permission checks.

### 3.4 Permissions API

| Method | Path | Permission | Description |
|---|---|---|---|
| GET | `/permissions/catalog` | `accounts.read` | Module/action matrix |
| GET | `/permissions/builtin` | `accounts.read` | Role → pages/modals |
| GET | `/permissions/me` | `accounts.read` | Enhanced permission context |
| POST | `/permissions/check` | `accounts.read` | Batch `{keys:[]}` → `{allowed:{}}` |

---

## 4. Bootstrap (primary app entry)

`GET /v1/bootstrap` is the recommended **single fetch on app load** — returns
layout, RBAC pages/modals, and API prefix in one round-trip.

**Permission:** `accounts.read` (+ `platform.access_crm` at gateway)

**Response shape (abbreviated):**

```json
{
  "service": "crm",
  "api_prefix": "/api/v1/crm/v1",
  "session": {
    "email": "user@example.com",
    "role": "manager",
    "pages": ["overview", "accounts", "deals", "..."],
    "modals": ["create-account", "..."],
    "permissions": ["accounts.read", "deals.read", "..."]
  },
  "permissions": { "role": "manager", "canMutate": true, "isStaff": true },
  "page_titles": { "overview": "Command Tower", "..." },
  "roles": { "..." },
  "modules": ["crm", "dms", "erp", "lims", "wms", "scm"]
}
```

**Related session routes:**

| Method | Path | Purpose |
|---|---|---|
| GET | `/auth/session` | Session + permissions only (lighter than bootstrap) |
| GET | `/lookups/:kind?q=&limit=` | Modal dropdown data. `q` = case-insensitive contains on the label (plus code/email where the kind has them); `limit` defaults to the kind's page (200 for records) and is clamped to 200. Items carry `detail` (code/email) to tell same-named records apart. |
| GET | `/search?q=` | Global search |
| GET | `/notifications` | In-app notifications |
| GET | `/platform/status` | Upstream health (staff) |

**Lookup kinds:** `accounts`, `contacts`, `deals`, `segments`, `campaigns`,
`journeys`, `personas`, `events`, `outlets`, `contentLib`

---

## 5. Endpoint Catalog

All routes prefixed with base URL (§2). Listed permission is the **minimum**
service check; gateway also requires `platform.access_crm`.

### 5.1 Public probes (no auth)

| Method | Path |
|---|---|
| GET | `/health`, `/healthz`, `/ready` |
| GET | `/v1/health`, `/v1/health/live`, `/v1/health/ready` |

OAuth callbacks (browser redirect from Google/Microsoft):

| Method | Path |
|---|---|
| GET | `/integrations/oauth/:provider/callback` |

### 5.2 Dashboard

| Method | Path | Permission |
|---|---|---|
| GET | `/overview` | `accounts.read` |
| GET | `/pipeline/board` | `deals.read` |
| GET | `/deals/forecast` | `deals.read` |
| GET | `/sales-targets`, `/sales-targets/progress` | `deals.read` |
| POST / PATCH / DELETE | `/sales-targets[/:id]` | `sales_targets.manage` |

**Sales targets are manager-only.** `sales_targets.manage` ("Set and change
sales targets") is granted to `crm-administrator` and `crm-sales-manager`
only; `crm-sales-rep` gets 403 on every target write (it used to be
`deals.update`). Everyone with `deals.read` still reads targets and progress.
Hide the create/edit/delete controls unless `/permissions/check` allows
`sales_targets.manage`.

`/pipeline/board`: a `sales_rep` sees only their own deals and `?owner=` is
ignored for them (managers keep `?owner=` as a filter); the `summary` is
scoped the same way. Each column has `count`, `amount` and `weighted_sum` over
**all** its deals, `shown` (deals in `deals`, at most `column_cap`, 100) and
`truncated` (`count > shown`). `/overview`'s `pipeline` summary and
`/deals/forecast` follow the same scope.

### 5.3 Sales CRM

| Resource | List | Get | Create | Patch | Delete |
|---|---|---|---|---|---|
| Accounts | `GET /accounts` | `GET /accounts/:id` | POST | PATCH | DELETE |
| Account 360 | — | `GET /accounts/:id/360` | — | — | — |
| Contacts | `GET /contacts` | `GET /contacts/:id` | POST | PATCH | DELETE |
| Leads | `GET /leads` | `GET /leads/:id` | POST | PATCH | DELETE |
| Deals | `GET /deals` | `GET /deals/:id` | POST | PATCH | DELETE |
| Quotes | `GET /quotes` | `GET /quotes/:id` | POST | PATCH | DELETE |

**Actions:**

| Method | Path | Permission |
|---|---|---|
| POST | `/leads/:id/convert` | `leads.update` |
| PATCH | `/deals/:id/stage` | `deals.update` |
| POST | `/deals/:id/won` | `deals.update` |
| POST | `/quotes/:id/send` | `quotes.update` |
| POST | `/quotes/:id/sign` | `quotes.update` |
| GET | `/accounts/duplicates` | `accounts.read` |
| POST | `/accounts/:id/merge` | `accounts.update` + `accounts.delete` |
| GET | `/contacts/duplicates` | `contacts.read` |
| POST | `/contacts/:id/merge` | `contacts.update` + `contacts.delete` |

**Duplicates and merge:** `GET …/duplicates` returns `{data: [{key, reasons,
members, suggested_survivor_id}], meta: {total}}`; `reasons` ⊆
`name|email|phone`; each member carries `references` (rows that would move).
Customer names compare lowercased with punctuation and trailing legal suffixes
(ltd, limited, co, inc, (u), …) dropped; contacts match on name only within the
same customer. Phones compare on their trailing nine digits. `POST
…/:id/merge {"from_ids": [...]}` keeps `:id`, repoints every reference (and
`account_name`), fills the survivor's blank fields from the duplicates (in
`from_ids` order), deletes the duplicates and writes an audit entry, all in
one transaction; it returns `{survivor_id, merged_ids, moved, filled}`.
Self-merge or a bad body → 400; an unknown or out-of-scope id → 404.

**Sales rep scoping:** when role is `sales_rep`, list endpoints auto-filter
by `claims.Email` as owner. So do `/search`, `/notifications` and
`/ai/suggestions`.

**Stage moves** (`PATCH /deals/:id` with `stage`, `/deals/:id/stage`,
`/deals/:id/won` or `/deals/:id/lost`):
won stamps `won_at` (kept on a repeated won), lost stamps `lost_at` with
probability 0, an open stage clears both and takes the stage's default
probability when the stage changes. Moving a won deal that has a
`finance_ar_ref` out of won (including to lost) is **409**: reverse the receivable in finance first.

### 5.3.0 Territories and lead assignment rules

| Method | Path | Permission |
|---|---|---|
| GET | `/territories`, `/assignment-rules` | `leads.read` |
| POST | `/territories`, `/assignment-rules` | `routing.manage` |
| PATCH / DELETE | `/territories/:id`, `/assignment-rules/:id` | `routing.manage` |

`routing.manage` ("Manage territories and lead assignment rules") is granted
to `crm-administrator` and `crm-sales-manager` only; `crm-sales-rep` gets 403
on every write (create used to be `leads.update`). Lists return `{data: [...]}`.

**Territory** `{id, name, region, owner_email, created_at, updated_at}`.
POST and PATCH take `name`, `region`, `owner_email`.

**Assignment rule** `{id, name, region, segment, min_score, owner_email,
priority, active, created_at, updated_at}`. POST takes `name`, `region`,
`segment`, `min_score`, `owner_email`, `priority` (0 or omitted = 100); a new
rule is always `active`. PATCH takes the same fields plus `active` (`false`
parks a rule without deleting it).

- PATCH is sparse: send only the keys that change; omitted or `null` keys are
  left alone. `name` and `owner_email` may not be set blank (400, as at
  create). A wrong type is 400. PATCH returns 200 with the whole updated
  object, the same shape as a list item. An empty body returns the row as is.
- DELETE returns 204.
- An unknown or malformed id is 404 on PATCH and DELETE.
- **Deleting a territory is never blocked.** Nothing points at a territory by
  id: leads and rules carry a free-text `region`, and the region picker
  (`/lookups/territories`) only offers territory regions as values. So no 409
  and nothing is nulled; leads and rules keep their `region`. What changes is
  routing: the territory's `owner_email` is no longer the fallback owner for
  new leads in that region.
- **Routing takes effect at once.** `POST /leads` with no `owner` takes the
  owner of the first active rule (by `priority`, then `name`) whose `region`,
  `segment` (blank = any) and `min_score` match, else the owner of a territory
  with the same region. Rules and territories are read on every lead create,
  so an edited, parked or deleted rule (or territory) applies to the next
  lead; leads already created keep their owner.
- Every create, patch and delete writes an audit entry (`TerritoryCreated|
  Updated|Deleted`, `AssignmentRuleCreated|Updated|Deleted`).

### 5.3.1 Commissions

| Method | Path | Permission |
|---|---|---|
| GET | `/commission-plans` | `commissions.read` |
| POST / PATCH / DELETE | `/commission-plans[/:id]` | `commissions.manage` |
| GET | `/commissions?period=YYYY-MM&owner_id=&status=` | `commissions.read` |
| GET | `/commissions/summary?period=YYYY-MM` | `commissions.read` |
| POST | `/commissions/:id/approve` | `commissions.manage` |
| POST | `/commissions/pay` `{"ids":[…],"payout_ref":"…"}` | `commissions.manage` |
| POST | `/commissions/sync` | `commissions.manage` |

**Tiers (0024).** A plan may carry `tiers`: `[{threshold_pct, rate_pct}]`.
The response always includes `tiers` (`[]` when the plan is flat), sorted
ascending by threshold. On POST/PATCH, thresholds must be unique and in
0–1000, and rates in 0–100; anything else is a 400. `null` or `[]` clears the
tiers. When a deal is won:

- `attainment_pct` = the owner's won amount in the calendar quarter of
  `won_at`, counting deals up to and including this one, divided by the
  owner's sales target for that quarter, × 100.
  - "Won" and the quarter window follow `/sales-targets/progress`.
  - The target is the owner's `active` `crm_sales_targets` rows for
    `YYYY-Qn` with `target_usd > 0`, summed.
- Targets exist in USD only. A deal in another currency therefore has no
  comparable target and gets the flat rate; amounts are never converted.
- The rate is the `rate_pct` of the highest tier whose
  `threshold_pct ≤ attainment_pct`.
- The plan's flat `rate_pct` applies when there are no tiers, no comparable
  target, or no tier is reached.

Accruals carry `tier_threshold_pct` and `attainment_pct`:

- `tier_threshold_pct` is the tier that applied; `null` means the flat rate
  applied.
- `attainment_pct` is `null` when attainment was not computed, i.e. the plan
  has no tiers or there was no comparable target.

Both fields are recomputed while the accrual is still `accrued`, with
attainment taken as of the original won time. They are frozen once the
accrual is approved.

- Lists and the summary use the `{data, meta}` envelope; approve returns the
  accrual, pay returns `{data: [accruals]}`, sync returns
  `{scanned, created, no_plan}`.
- Money is a JSON number in the deal's currency (`currency` on every row).
  The summary is one row per owner per currency; never add across currencies.
- `owner_id` is the deal owner's email (the CRM stores no other owner id);
  `owner_name` currently echoes it.
- An accrual is written when a deal becomes won (any path: PATCH, `/stage`,
  `/won`, create-as-won, `/sync`). Reopen/lost/delete reverses accrued and
  approved rows; paid rows are never reversed by the system.
- Without `commissions.manage`, a `sales_rep` sees only their own accruals.
- 409: pay with any id not `approved`; approve a non-`accrued` row; delete a
  plan an accrual references (deactivate with `PATCH {"active": false}`).

### 5.3.2 Deal workspace (0023)

**Deal fields.** `GET /deals` and `GET /deals/:id` now also return the fields
below; `POST /deals` and `PATCH /deals/:id` accept the writable ones. PATCH is
sparse; `null` or `""` clears a nullable field.

| Field | Type | Notes |
|---|---|---|
| `next_step` | string \| null | |
| `next_step_due` | `"YYYY-MM-DD"` \| null | 400 if not a date |
| `forecast_category` | `pipeline` \| `best_case` \| `commit` \| `closed` \| `omitted` | Effective value. When never set it is derived: won/lost → `closed`; probability ≥ 70 → `commit`; ≥ 40 → `best_case`; else `pipeline`. Send `null` to go back to derived. |
| `forecast_category_set` | bool | Read-only. true when a user chose the category. |
| `lost_reason` | string \| null | Cleared automatically when the deal leaves `lost`. |
| `won_at`, `lost_at` | RFC 3339 \| null | Read-only. `won_at` is set when a deal is created already won, and is kept (not re-stamped) when it is marked won again. |
| `closed_at` | RFC 3339 \| null | Read-only. `won_at`, else `lost_at`. |
| `line_items` | array (never null) | `{id, product, description, quantity, unit_price, discount_pct, term_months \| null, total}`. `id` is assigned when omitted; `total` is computed by the server: quantity × unit_price × (1 − discount_pct/100), rounded to 2 dp. When the array is non-empty, `amount` is the sum of totals and any client `amount` is ignored, also on a later PATCH that sends only `amount`. Sending `[]` clears the breakdown and lets `amount` be set directly again. |

`close_date` keeps its existing timestamp serialisation.

**Mark lost.** `POST /deals/:id/lost` `{reason}` (`deals.update`). `reason` is
required (400 if blank). Moves the deal to `lost` through the same store path
and transaction as `PATCH /deals/:id/stage` (history row, commission reversal),
then sets `lost_reason`. `lost_at` is kept if the deal was already lost. A
sales rep gets 404 for another rep's deal. Returns the deal.

**Change history.** `GET /deals/:id/history` (`deals.read`; reps only for their
own deals) → `{data:[{changed_at, changed_by, field, from, to}]}`, newest
first. One row per changed field per write, written in the write's
transaction by create, PATCH, stage change, won, lost and lead conversion.
Fields: `stage`, `amount`, `currency`, `close_date` (`"YYYY-MM-DD"`),
`probability`, `forecast_category` (the effective value, so a probability
change that moves the derived category also logs a row) and `owner`. On create
every field with a value gets a row with `from: null`. `changed_by` is the
token's name, else its email, else `system`. Deals edited only before 0023
have no history.

**Slippage / waterfall.** `GET /deals/slippage?period=YYYY-Qn[&owner=]`
(`deals.read`; UTC calendar quarter, default the current one; 400 on a bad
period; reps see only their own deals) →

```json
{"data":[{"currency":"USD","starting":0,"added":0,"pulled_in":0,"slipped_out":0,"won":0,"lost":0,"ending":0,
          "starting_count":0,"added_count":0,"pulled_in_count":0,"slipped_out_count":0,
          "won_count":0,"lost_count":0,"ending_count":0}],
 "meta":{"total":1,"period":"2026-Q4","period_start":"2026-10-01","period_end":"2026-12-31","as_of":"<RFC 3339>"}}
```

Population: open (not won/lost) deals whose `close_date` is inside the
quarter. The window runs from the quarter start to `as_of` = min(now, quarter
end), replaying `crm_deal_history`:

- `starting`: in the population at the quarter start.
- `added`: created in the window with a close date in the quarter (a deal
  created already won/lost counts here and then in won/lost). A deal
  reopened from won/lost into the population also counts as added.
- `pulled_in`: close date moved into the quarter from outside it. That is
  usually from a later date, but a move from an earlier date or from no date
  counts too.
- `slipped_out`: close date moved from inside the quarter to outside it. That
  is usually to a later date, but a move to an earlier date or a cleared date
  counts too.
- `won` / `lost`: left the population by being won / lost in the window.
- `ending`: in the population at `as_of`. For the current quarter that is
  "open and closing in the quarter now". For a past quarter it is the position
  at quarter end. For a future quarter, starting = ending = today's position.

Counts always reconcile: starting + added + pulled_in − slipped_out − won −
lost = ending. Money is valued at each event: a won or lost exit at the closing
amount, other moves at the amount before the move, ending at `as_of`. So money
reconciles unless an amount or currency changed while the deal was in the
population. **No history before 0023:** a deal without history rows is
reconstructed from its current values. The exception is that a deal now won or
lost counts as open until its `won_at` / `lost_at`.

**Notification preferences.** `GET` / `PUT /notification-preferences`. Any
authenticated user, for themselves only; there is no permission code (401
without a token). The key is the token email, lower-cased, or the subject when
the token has no email.

```json
{"data":{"events":{"deal_assigned":{"in_app":true,"email":false}, "deal_stage_changed":{…}, "deal_won":{…},
  "deal_lost":{…}, "follow_up_due":{…}, "commission_approved":{…}, "commission_paid":{…}, "mention":{…}}}}
```

PUT takes `{"events":{…}}` with the same shape and returns the stored result.
It answers 400 for an unknown top-level key, event or channel, or for a
non-boolean value. The default is in_app true, email false. An event or
channel left out of a PUT is stored at its default, because PUT replaces the
whole set. Preferences are only stored: no delivery reads them yet.

### 5.4 Marketing

| Area | Key routes |
|---|---|
| Hub | `GET /marketing/hub`, `/marketing/demand-gen` |
| Segments | CRUD `/segments` |
| Journeys | CRUD `/journeys`, steps, enroll, activate |
| Personas | CRUD `/personas` |
| Events | CRUD `/events` |
| Content | CRUD `/content/assets` |
| Email | `/email/sends` |
| Social | `/social/posts` |
| SEO | `/seo/keywords`, `/seo/audit` |
| Budget | `/marketing/budget` |
| MQLs | `/mqls` |
| Brand | `/brand-kit` |
| Campaigns | CRUD `/campaigns` |

Permissions follow `{module}.read|create|update|delete` per resource.

Marketing writes answer **404** for an unknown or malformed id, **400** with a
message for a wrong type, a missing required value or an invalid quarter, and
**409** for a refused state change. PATCH accepts every field create accepts:
personas `seniority`, `content_tags` (string or array of strings); events
`budget_usd`, `mql_target`, `starts_on`, `ends_on`; budget plans `channels`
(merged per key), `mql_target`, `sql_target`, `won_target`. Budget `quarter`
must look like `2027-Q1` or `Q1 2027`. `POST /marketing/budget/:id/publish`
sets `published_at`/`publish_ref`; after that, PATCHing `quarter`, `channels`
or targets is 409 unless the body has `"reopen": true`, which clears the
publish state (publish again so finance gets the new figures).

### 5.5 Engagement

| Method | Path | Permission |
|---|---|---|
| GET/POST/PATCH/DELETE | `/activities` | `activities.*` |
| GET | `/activities/stream` | `activities.read` (SSE) |
| POST | `/exports/views/:page` | `exports.create` |
| GET | `/exports/jobs/:id` | `exports.read` (requester only) |
| GET | `/exports/jobs/:id/download` | `exports.read` (requester only) |
| CRUD | `/tickets` | `tickets.*` |
| CRUD | `/loyalty/*` | `loyalty.*` |

### 5.6 Bridge / DMS integration

| Method | Path | Permission |
|---|---|---|
| GET | `/bridge/status` | `bridge.read` |
| POST | `/bridge/sync` | `bridge.update` |
| GET | `/bridge/streams` | `bridge.read` |
| GET | `/bridge/pending-imports` | `bridge.read` |
| CRUD | `/outlets` | `outlets.*` |
| GET | `/outlets/:id/360` | `outlets.read` |
| POST | `/export-customers` | `accounts.read` |

### 5.7 Intelligence & AI

| Method | Path | Permission |
|---|---|---|
| GET | `/insights/summary` | `insights.read` |
| GET | `/insights/signals` | `insights.read` |
| GET | `/ai/suggestions[?deal_id=]` | `ai.read` |
| POST | `/ai/copilot/chat` | `ai.create` |

### 5.8 Audit

| Method | Path | Permission |
|---|---|---|
| GET | `/audit` | `audit.read` |
| GET | `/audit/:id` | `audit.read` |
| POST | `/audit` | `audit.create` |

### 5.9 Integrations (OAuth)

| Method | Path | Notes |
|---|---|---|
| GET | `/integrations/status` | Connection health |
| GET/POST/PATCH/DELETE | `/integrations/connections` | CRM connections |
| GET | `/integrations/oauth/:provider/start` | Start OAuth (authenticated) |
| GET | `/integrations/oauth/:provider/callback` | Public callback |
| POST | `/integrations/calendar/sync` | Calendar sync |
| POST | `/integrations/email/sync` | Email sync |

Default OAuth redirect URLs (via gateway):

```
http://localhost:8080/api/v1/crm/v1/integrations/oauth/google/callback
http://localhost:8080/api/v1/crm/v1/integrations/oauth/microsoft/callback
```

### 5.10 Admin (staff)

| Method | Path | Notes |
|---|---|---|
| GET | `/admin/audit-logs` | Staff |
| GET | `/admin/monitoring/summary` | Staff |
| GET | `/admin/monitoring/activity` | Staff |
| POST | `/admin/bridge/sync` | Staff |

---

## 6. Pagination & list conventions

Query params: `limit`, `offset`, `q`, `owner`, `stage`, `status`

Response:

```json
{
  "data": [ /* T[] */ ],
  "meta": { "total": 120, "limit": 50, "offset": 0 }
}
```

---

## 6b. Exports, deal diagnostics, signals and copilot

All four are confined to what the caller can see on the list endpoints: a
`crm-sales-rep` sees only records they own (activities: theirs or on an
account they own). A rep whose token has no email gets nothing.

**Exports.** `POST /exports/views/:page {range, format}` builds the file in
the request and answers `202` with the finished job. Pages: `dashboard` /
`overview` (deals, accounts, leads, activities — a zip of CSVs), `forecasts`
(open deals whose close date falls in the range), and one CSV each for
`deals`, `accounts`, `contacts`, `leads`, `activities`, `quotes`, `tickets`.
Ranges: `week`, `month`, `quarter`, `year` (calendar period to date, UTC;
rows updated in it — activities by `occurred_at`) or `all`. Unknown page or
range is `400`. Only CSV is produced; `format` is echoed as
`requested_formats`.

```json
{"job_id":"<uuid>","id":"<uuid>","page":"deals","range":"all","formats":"csv","requested_formats":"xlsx",
 "status":"completed","result_url":"/v1/exports/jobs/<uuid>/download","filename":"crm-deals-all-20261212.csv",
 "size_bytes":1234,"row_counts":{"deals":12},"created_at":"…","completed_at":"…","eta_sec":0}
```

A failed job has `"status":"failed"`, `"error":"…"` and `"result_url":""`.
`GET /exports/jobs/:id` returns the same fields (no `job_id`); download is
`GET /exports/jobs/:id/download` (`Content-Disposition: attachment`). Both are
`404` to anyone but the requester. Files are kept 7 days, then the download is
`410` and the job shows `"expired":true`. The cap is 20 MiB.

**Deal diagnostics.** `GET /ai/suggestions[?deal_id=][&limit=20]` — rules over
deal data, no model. `deal_id` the caller cannot see is `404`.

```json
{"suggestions":[{"type":"close_date_passed","rule":"close_date_passed","severity":"high","priority":"high",
  "title":"Close date passed: Big deal","reason":"The expected close date 2026-12-01 passed 11 days ago and the deal is still in proposal.",
  "action":"Agree a new close date with the buyer, or mark the deal lost.",
  "deal_id":"…","deal_name":"Big deal","account":"Acme","account_id":"…","stage":"proposal","owner":"rep@…",
  "amount":5000,"currency":"USD","probability":58,"close_date":"2026-12-01"}],
 "deals_checked":14,"rules":["close_date_passed","…"],"source":"rules","generated_at":"…","deal_id":"(when asked)"}
```

Rules: `close_date_passed` (high), `close_soon_early_stage` (lead/qualified
closing within 14 days; high within 7), `no_close_date` (low),
`no_recent_activity` (14 days medium, 30 high), `no_next_step` (nothing
planned; medium in proposal/negotiation), `overdue_follow_up` (medium),
`probability_stage_mismatch` (30+ points off the stage default; low),
`missing_primary_contact` (low; medium when a late-stage deal's account has
no contacts). Closed deals have none.

**Signals.** `GET /insights/signals[?limit=20]`, computed on read:

```json
{"data":[{"id":"close_date_passed:<deal>","type":"close_date_passed","kind":"risk","strength":"high",
  "signal":"Close date slipped: Big deal","reason":"…","action":"…","observed_at":"…",
  "account_id":"…","account":"Acme","deal_id":"…","deal_name":"Big deal"}],"generated_at":"…"}
```

Types: `close_date_passed`, `deal_stalled` (no update or activity 30 days;
high at 60), `account_gone_quiet` (open deals, no activity 30 days; high at
60), `critical_ticket_open` (P1 or SLA breached), `quote_expired_unsigned`
(risk); `engagement_up` (3+ activities in 7 days), `quote_awaiting_signature`
(buying).

**Copilot.** `POST /ai/copilot/chat {message}`:

```json
{"reply":"…model text…","source":"ai","actions":[{"label":"…","page":"deals","id":"<deal>","reason":"…","severity":"high"}]}
{"reply":"","source":"unavailable","unavailable_reason":"not_configured|upstream_error|empty_reply",
 "message":"The AI assistant is not available right now, …","actions":[…]}
```

`actions` come from the diagnostics above, never from the model.

---

## 7. Realtime (SSE)

`GET /activities/stream` — `text/event-stream`, server polls every ~8s.

**Next.js note:** browser `EventSource` cannot send `Authorization` headers.
Use one of:
- BFF route that proxies SSE with server-side token
- Query param token (only if your gateway policy allows it — CRM default does not)

Pattern matches fleet SSE guidance in
[services/operations/fleet/docs/FRONTEND_INTEGRATION.md](../../operations/fleet/docs/FRONTEND_INTEGRATION.md).

---

## 8. Error Conventions

| Status | Meaning | Frontend action |
|---|---|---|
| 400 | Validation | Inline field error |
| 401 | Missing / invalid token | Refresh → re-login |
| 403 | Permission denied | Hide control |
| 404 | Not found | Soft state |
| 409 | Conflict | Re-fetch |
| 500 | Server error | Toast + retry |
| 503 | Dependency down | Maintenance banner |

---

## 9. TypeScript client

Use [crm-api.ts](./crm-api.ts) as the starting point:

```ts
import { crmApi } from "./crm-api";

const boot = await crmApi.bootstrap(accessToken);
const accounts = await crmApi.accounts.list(accessToken, { limit: 50, offset: 0 });
```

Extend the client for marketing/journey routes as your Next.js app grows.

---

## 10. Quickstart Checklist

- [ ] Set `NEXT_PUBLIC_CRM_API_URL` and `NEXT_PUBLIC_AUTH_API_URL`.
- [ ] Implement OAuth login + silent refresh.
- [ ] Confirm JWT `aud` includes `iag.gateway` and `iag.crm`.
- [ ] Confirm `platform.access_crm` (or superadmin).
- [ ] On app load: `GET /bootstrap` — one round-trip for layout + RBAC.
- [ ] Cache `session.pages` / `session.modals` for nav gating.
- [ ] Use `/permissions/check` for fine-grained button visibility.
- [ ] Wire SSE via BFF if using activity stream.
- [ ] Register OAuth redirect URLs in Google/Microsoft consoles.

---

## See Also

- [README.md](../README.md)
- [crm-api.ts](./crm-api.ts)
- [PRODUCTION_CHECKLIST.md](./PRODUCTION_CHECKLIST.md)
- [docs/RBAC.md](../../../../docs/RBAC.md)
- Auth: [shared/services/authentication](../../../../shared/services/authentication)
- Sibling guide: [contract-management FRONTEND_INTEGRATION.md](../../contract-management/docs/FRONTEND_INTEGRATION.md)
