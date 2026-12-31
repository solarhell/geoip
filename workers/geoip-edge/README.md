# GeoIP Edge Worker (`workers/geoip-edge`)

**100% Pure Cloudflare (Workers + R2) — zero VPS, zero `geoipd` server, zero Cloudflare Tunnel, zero Access tokens required.**

Provides a full-featured, open-source **Web Lookup Playground UI**, **CORS-enabled REST API**, **Stateless Streamable HTTP MCP server (`/mcp`)**, and **`/llms.txt`** backed by pre-merged **GEOS v1** binary shards (`MaxMind GeoLite2 City/Country/ASN` + `ip2region` CN province/city/ISP supplement) automatically published to Cloudflare R2 by GitHub Actions.

Built for browser extensions (such as `solarhell/HTTP-Status` v2.0), CLI tools (`curl`), human visitors, and AI agents.

## Architecture (Pure Cloudflare Workers + R2)

```text
GitHub Actions (.github/workflows/publish.yml, twice daily)
  ├── Fetches freshest MaxMind GeoLite2 + ip2region databases
  ├── Compiles merged IPv4 (/8) & IPv6 (/16) GEOS v1 gzip binary shards (Go)
  └── Incrementally uploads only changed shards (~344 total / ~54 MB) + atomic edge/v1/manifest.json (~33 KB) to R2
                                        │
                                        ▼ (in-process R2 binding — zero VPS / zero Tunnel)
                      [Cloudflare Worker: geoip-edge]
                        ├── Strict IP literal parser (zero DNS / zero SSRF, ::ffff: unmap)
                        ├── 0 ms local RFC-special classification (private, loopback, CGNAT, ULA, TEST-NET, ...)
                        ├── Rate Limiting Binding (IPv4 /32 or IPv6 /64: 30 req/min single, 6 req/min batch)
                        ├── caches.default (stores normalized GeoRecord JSON & immutable shards; IPv6 keyed by /64; TTL <= 24h)
                        └── Native DecompressionStream("gzip") + O(log N) binary search (<1 ms CPU)
```

- **Full-featured open-source experience**: Web UI with quick-try sample chips (`My IP`, `8.8.8.8`, `1.1.1.1`, `114.114.114.114`, `2001:4860:4860::8888`, `10.0.0.1`) and copyable cURL / REST / Batch / MCP snippets.
- **Zero VPS / Free-Tier friendly**: ~25–40 MB total R2 storage, content-addressed incremental shard updates (minimal Class A writes), and edge-cached shards + IP records.
- **Optional Enterprise Fallback**: If you also run private `geoipd` instances, you can optionally set `GEOIP_ORIGIN_PRIMARY` / `GEOIP_ORIGIN_SECONDARY` (with optional `GEOIP_ORIGIN_TOKEN` Bearer auth or Cloudflare Access Service Token secrets) as a fallback when R2 is not populated.
- **Graceful Degradation**: If R2 has no manifest yet (and no origin is configured), self-IP queries (`GET /` without `?ip=` and `GET /api/v1/ip`) degrade cleanly to `request.cf` (`source: "cloudflare_cf"`, `degraded: true`, `Cache-Control: private, no-store`), while specified IP queries return a structured `503`.

## 5-Minute Open-Source Deployment (Pure Cloudflare)

### Step 1: Create a Cloudflare R2 Bucket & R2 API Token
1. In Cloudflare Dashboard -> **R2 Object Storage**, create a bucket named `geoip-edge-data` (or any name and update `bucket_name` in [`wrangler.jsonc`](wrangler.jsonc)).
2. Create an **R2 API Token** with **Object Read & Write** permission on that bucket and note:
   - `R2_ACCOUNT_ID` (Cloudflare Account ID)
   - `R2_BUCKET` (e.g. `geoip-edge-data`)
   - `R2_ACCESS_KEY_ID`
   - `R2_SECRET_ACCESS_KEY`

### Step 2: Populate R2 via GitHub Actions (Automatic Twice-Daily Updates)
1. In your GitHub repo -> **Settings -> Secrets and variables -> Actions**:
   - **Option A (Simplest — 1 Token for both R2 publish & Worker deploy)**:
     - Secrets: `CLOUDFLARE_API_TOKEN` (with **Workers Scripts: Edit** + **Workers R2 Storage: Edit**) + `CLOUDFLARE_ACCOUNT_ID`
     - Optional Variable: `R2_BUCKET` (defaults to `geoip-edge-data`)
   - **Option B (Dedicated R2 S3 API Token)**:
     - Secrets: `R2_ACCOUNT_ID`, `R2_BUCKET`, `R2_ACCESS_KEY_ID`, `R2_SECRET_ACCESS_KEY`
   - **Data source** (choose either):
     - Official MaxMind: Secrets `MAXMIND_ACCOUNT_ID` + `MAXMIND_LICENSE_KEY`, **or**
     - Open mirror: Repository Variable `MMDB_MIRROR_BASE` (see root [`README.md`](../../README.md))
2. Go to **Actions -> Publish GeoIP Databases -> Run workflow**.
   - `geoip-publisher --publish-edge-r2` compiles all IPv4/IPv6 shards (~344 shards, ~54 MB total, ~33 KB manifest) and uploads them incrementally to `edge/v1/` in your R2 bucket.

### Step 3: Deploy the Worker
Deploy locally:
```bash
cd workers/geoip-edge
pnpm install
pnpm run check    # tsc + vitest (workerd) + wrangler deploy --dry-run
pnpm run deploy
```
Or deploy directly from GitHub Actions via **Actions -> Deploy Edge Worker** (configure Secrets `CLOUDFLARE_API_TOKEN` + `CLOUDFLARE_ACCOUNT_ID`).

*(Optional)* Add a custom domain `routes` entry in [`wrangler.jsonc`](wrangler.jsonc) (e.g. `geoip.yourdomain.com`).

## Public Endpoints

### 1. Web UI & Content Negotiation
- `GET /` — Looks up the visitor's own IP (`CF-Connecting-IP`). Always returns `Cache-Control: private, no-store` and `Vary: Accept, User-Agent`.
- `GET /?ip=8.8.8.8` — Deep-link directly to any IPv4 or IPv6 lookup result.
- **Content negotiation** (or explicit `?format=html|json|text`):
  - Browsers (`Accept: text/html`) -> Responsive HTML playground with quick-try IP chips, coordinates paired with `accuracy_radius` (km), copy buttons, API/MCP snippets, and MaxMind attribution footer.
  - JSON clients (`Accept: application/json`) -> Normalized `GeoRecord` JSON.
  - CLI tools (`curl`, `wget`, `Accept: text/plain`) -> Concise plain-text summary.
- **Cache poisoning protection**: `caches.default` stores **only** internal normalized `GeoRecord` JSON under `https://cache.internal/v1/ip/<ipv4-or-ipv6-prefix64>` and immutable R2 shards — never negotiated HTML/Text HTTP responses.

### 2. REST API (Full CORS + `OPTIONS` Preflight)
- `GET /api/v1/ip` — Caller's own IP (`Cache-Control: private, no-store`).
- `GET /api/v1/ip/:ip` — Lookup specified IPv4 or IPv6 literal (URL-encoded or raw IPv6).
- `POST /api/v1/batch` — Batch lookup (max body: **4 KB**, max **20 IPs**):
  ```json
  { "ips": ["8.8.8.8", "114.114.114.114", "2001:4860:4860::8888", "10.0.0.1"] }
  ```
  Deduplicates canonical IPs, intercepts non-public IPs locally in 0 ms, coalesces IPv6 addresses sharing a `/64` prefix, reuses memoized R2 shards within the request, and returns a unified summary.

### 3. Agent & MCP Capabilities
- `POST /mcp` — Stateless Streamable HTTP MCP endpoint returning `application/json` directly (max body: **8 KB**; `GET /mcp` returns `405 Method Not Allowed`, no SSE).
  - Allowed JSON-RPC methods: `initialize`, `ping`, `tools/list`, `tools/call` (plus `notifications/initialized` -> `202 Accepted`).
  - Exposed tools (strict IP literals only): `lookup_ip({ ip })` and `batch_lookup_ips({ ips })`.
- `GET /llms.txt` — Concise API / MCP specification and MaxMind GeoLite2 attribution.

## Integration Guide for `solarhell/HTTP-Status` v2.0

- **CORS**: `Access-Control-Allow-Origin: *`, `Access-Control-Allow-Methods: GET, POST, OPTIONS`, `Access-Control-Allow-Headers: Content-Type, Accept, X-GeoIP-Purpose, MCP-Protocol-Version` (compatible with Chrome/Firefox MV3 extensions, including "On click" host permissions).
- **Single IP popup lookup**: `GET https://<your-domain>/api/v1/ip/<ip>`
- **Multi-hop / redirect chain batch lookup**: `POST https://<your-domain>/api/v1/batch` with `{"ips": [...]}`
- **Deep-link from extension to full web view**: `https://<your-domain>/?ip=<ip>`

## Compliance & Security Controls

- **MaxMind GeoLite2 EULA**:
  - Required attribution (`"This product includes GeoLite2 Data created by MaxMind, available from https://www.maxmind.com."`) appears in the Web UI footer, REST API responses, plain text output, `/llms.txt`, and MCP metadata/responses.
  - Edge cache TTL is strictly clamped to `<= 86400` seconds (24h).
  - `db_epoch` is verified on both shard/origin lookup and cache read: if older than **29 days**, the Worker logs `geoip_db_stale`, sets `db_stale: true` and `X-GeoIP-DB-Stale: true`, skips edge caching, and rejects with `503` when `STALE_DB_MODE="reject"`.
  - Coordinates (`latitude` / `longitude`) are always paired with `accuracy_radius` (km) and a coarse-location notice.
- **IPv6 `/64` normalization**: public IPv6 (`2000::/3`) edge cache keys and rate-limit buckets normalize to `/64` while responses always restore the caller's exact canonical `/128` `ip`.

## Optional: Hybrid / Enterprise `geoipd` Origin Mode

If you already operate `geoipd` sidecars and prefer live ConnectRPC origin lookup instead of R2 shards:
1. Set `GEOIP_ORIGIN_PRIMARY` (and optional `GEOIP_ORIGIN_SECONDARY`) in `wrangler.jsonc`.
2. Protect your origin with either a Bearer token (`wrangler secret put GEOIP_ORIGIN_TOKEN`) behind Nginx/Caddy, or Cloudflare Access (`wrangler secret put CF_ACCESS_CLIENT_ID` & `CF_ACCESS_CLIENT_SECRET`).
3. Ensure your reverse proxy or Tunnel exposes **only** `^/geoip\.v1\.GeoIPService/Lookup$` (never `/status` or `/metrics`).

## Local Development & Verification

```bash
cd workers/geoip-edge
pnpm install
pnpm run typecheck               # TypeScript strict check
pnpm run test                    # Vitest in real workerd Workers runtime (with Miniflare R2)
pnpm run deploy:dry-run          # Bundle + binding verification
```
