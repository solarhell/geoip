# GeoIP Edge Worker (`workers/geoip-edge`)

Cloudflare Worker edge cache gateway providing a dual-mode **Web Lookup UI**, **CORS-enabled REST API**, **Stateless Streamable HTTP MCP server (`/mcp`)**, and **`/llms.txt`** in front of existing [`geoipd`](../../cmd/geoipd/) ConnectRPC origins.

Built for browser extensions (such as `solarhell/HTTP-Status` v2.0), CLI tools (`curl`), human users, and AI agents.

## Architecture (Option A+)

```text
Browser / HTTP-Status Ext / curl / AI Agent
                    │
                    ▼
   [Cloudflare Worker: geoip-edge]
     ├── Strict IP literal parser (zero DNS / zero SSRF, ::ffff: unmap)
     ├── 0ms local RFC-special classification (private, loopback, CGNAT, ULA, TEST-NET, ...)
     ├── Rate Limiting Binding (IPv4 /32 or IPv6 /64: 30 req/min single, 6 req/min batch)
     ├── caches.default (stores normalized GeoRecord JSON ONLY; IPv6 keyed by /64; TTL <= 24h)
     └── HA Origin Failover (Primary -> Secondary) via Cloudflare Tunnel + Access Service Token
                    │  POST /geoip.v1.GeoIPService/Lookup (Connect JSON)
                    │  CF-Access-Client-Id / CF-Access-Client-Secret
                    │  X-GeoIP-Caller: geoip-worker
                    │  X-GeoIP-Purpose: web_ui | ext_popup | api | mcp
                    ▼
        [geoipd Primary / Secondary]
```

- **No MMDB/XDB parsing in TypeScript**: authoritative resolution remains in `geoipd`.
- **Internal endpoints never exposed**: `/status`, `/metrics`, and `/geoip.v1.*` return `404` at the edge.
- **Graceful degradation**:
  - When all `geoipd` origins are unreachable, **self-IP** queries (`GET /` without `?ip=` and `GET /api/v1/ip`) fall back to `request.cf` with `source: "cloudflare_cf"`, `degraded: true`, and `Cache-Control: private, no-store`.
  - Queries for **specified arbitrary IPs** (`GET /?ip=...`, `GET /api/v1/ip/:ip`, `POST /api/v1/batch`, `POST /mcp`) return a clear `503 Service Unavailable` error structure (never faking `request.cf`).

## Public Endpoints

### 1. Web UI & Content Negotiation
- `GET /` — Looks up the visitor's own IP (`CF-Connecting-IP`). Always returns `Cache-Control: private, no-store` and `Vary: Accept, User-Agent`.
- `GET /?ip=8.8.8.8` — Deep-link directly to any IPv4 or IPv6 lookup result.
- **Content negotiation** (or explicit `?format=html|json|text`):
  - Browsers (`Accept: text/html`) -> Responsive HTML page with search box, coordinates paired with `accuracy_radius` (km), copy buttons, and MaxMind attribution footer.
  - JSON clients (`Accept: application/json`) -> Normalized `GeoRecord` JSON.
  - CLI tools (`curl`, `wget`, `Accept: text/plain`) -> Concise plain-text summary.
- **Cache poisoning protection**: `caches.default` stores **only** internal normalized `GeoRecord` JSON under `https://cache.internal/v1/ip/<ipv4-or-ipv6-prefix64>` and never caches negotiated HTML/Text HTTP responses.

### 2. REST API (Full CORS + `OPTIONS` Preflight)
- `GET /api/v1/ip` — Caller's own IP (`Cache-Control: private, no-store`).
- `GET /api/v1/ip/:ip` — Lookup specified IPv4 or IPv6 literal (URL-encoded or raw IPv6).
- `POST /api/v1/batch` — Batch lookup (max body: **4 KB**, max **20 IPs**):
  ```json
  { "ips": ["8.8.8.8", "2001:4860:4860::8888", "10.0.0.1"] }
  ```
  Deduplicates canonical IPs, intercepts non-public IPs locally in 0 ms, coalesces IPv6 addresses sharing a `/64` prefix, checks `caches.default`, and fans out misses concurrently (`Promise.all` over HTTP/2) to `geoipd`.

### 3. Agent & MCP Capabilities
- `POST /mcp` — Stateless Streamable HTTP MCP endpoint returning `application/json` directly (max body: **8 KB**; `GET /mcp` returns `405 Method Not Allowed`, no SSE).
  - Allowed JSON-RPC methods: `initialize`, `ping`, `tools/list`, `tools/call` (plus `notifications/initialized` notification -> `202 Accepted`).
  - Exposed tools (strict IP literals only):
    - `lookup_ip({ ip })`
    - `batch_lookup_ips({ ips })` (1..20 items)
- `GET /llms.txt` — Concise API / MCP specification and MaxMind GeoLite2 attribution.

## Integration Guide for `solarhell/HTTP-Status` v2.0

- **CORS**: `Access-Control-Allow-Origin: *`, `Access-Control-Allow-Methods: GET, POST, OPTIONS`, `Access-Control-Allow-Headers: Content-Type, Accept, X-GeoIP-Purpose, MCP-Protocol-Version` (works with Chrome/Firefox MV3 extensions, including "On click" host permissions).
- **Caller telemetry**: requests carrying `Origin: chrome-extension://...`, `Origin: moz-extension://...`, or `X-GeoIP-Purpose: ext_popup` are automatically tagged `X-GeoIP-Purpose: ext_popup` when forwarding to `geoipd`.
- **Single IP popup lookup**: `GET https://<your-domain>/api/v1/ip/<ip>`
- **Multi-hop / redirect chain batch lookup**: `POST https://<your-domain>/api/v1/batch` with `{"ips": [...]}`
- **Deep-link from extension to full web view**: `https://<your-domain>/?ip=<ip>`

## Compliance & Security Controls

- **MaxMind GeoLite2 EULA**:
  - Required attribution (`"This product includes GeoLite2 Data created by MaxMind, available from https://www.maxmind.com."`) is included in the Web UI footer, REST API responses, plain text output, `/llms.txt`, and MCP tool metadata/responses.
  - Edge cache TTL is strictly clamped to `<= 86400` seconds (24h).
  - `db_epoch` is verified on both origin fetch and cache read: if older than **29 days**, the Worker logs a `geoip_db_stale` warning, sets `db_stale: true` and `X-GeoIP-DB-Stale: true`, skips edge caching, and optionally rejects with `503` when `STALE_DB_MODE="reject"`.
  - Displayed coordinates (`latitude` / `longitude`) are always paired with `accuracy_radius` (km) and a coarse-location notice.
- **IPv6 `/64` normalization**: public IPv6 (`2000::/3`) edge cache keys and rate-limit buckets normalize to `/64` while responses always restore the caller's exact canonical `/128` `ip`.

## Deployment

### 1. Expose `geoipd` Privately via Cloudflare Tunnel + Access
Configure your `cloudflared` ingress rule on each `geoipd` host to expose **only** the Lookup RPC path (never `/status` or `/metrics`):

```yaml
ingress:
  - hostname: geoip-origin-1.internal.example.com
    path: ^/geoip\.v1\.GeoIPService/Lookup$
    service: unix:/run/geoip/geoipd.sock
  - service: http_status:404
```

Protect both primary and secondary Tunnel hostnames with a **Cloudflare Access** policy allowing a **Service Auth** token (`Service Token`).

### 2. Configure `wrangler.jsonc` & Secrets
1. Update `GEOIP_ORIGIN_PRIMARY` (and optional `GEOIP_ORIGIN_SECONDARY`) and add your custom domain `routes` in [`wrangler.jsonc`](wrangler.jsonc).
2. Upload the Cloudflare Access Service Token as Wrangler secrets (never commit them):
   ```bash
   cd workers/geoip-edge
   pnpm install
   pnpm exec wrangler secret put CF_ACCESS_CLIENT_ID
   pnpm exec wrangler secret put CF_ACCESS_CLIENT_SECRET
   ```
3. Verify and deploy:
   ```bash
   pnpm run check
   pnpm run deploy
   ```

## Local Development & Verification

```bash
cd workers/geoip-edge
cp .dev.vars.example .dev.vars   # fill in local origin / Access credentials
pnpm install
pnpm run typecheck               # TypeScript strict check
pnpm run test                    # Vitest in real workerd Workers runtime
pnpm run deploy:dry-run          # Bundle + binding verification
```
