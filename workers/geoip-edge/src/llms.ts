import {
  COARSE_LOCATION_NOTICE,
  MAX_BATCH_BODY_BYTES,
  MAX_BATCH_IPS,
  MAX_MCP_BODY_BYTES,
  MAXMIND_ATTRIBUTION,
} from "./constants.js";

export function renderLlmsTxt(origin: string): string {
  const base = origin.replace(/\/+$/, "");
  return `# GeoIP Edge Service (solarhell/geoip)

> Fast, zero-server, IP-literal-only GeoIP lookup service running on Cloudflare Workers + R2 pre-merged GEOS v1 edge shards (MaxMind GeoLite2 + ip2region + RFC special classification, with optional geoipd ConnectRPC origin fallback).

## Endpoints

### Web UI & Deep-Links (Content-Negotiated)
- \`GET ${base}/\` — Looks up the caller's own IP (\`Cache-Control: private, no-store\`). Returns HTML for browsers, concise plain text for CLI tools (\`curl\`, \`Accept: text/plain\`), or JSON for \`Accept: application/json\`.
- \`GET ${base}/?ip=8.8.8.8\` — Deep-link lookup for a specific IPv4 or IPv6 literal (supports \`?format=html|json|text\`).

### REST API (CORS enabled)
- \`GET ${base}/api/v1/ip\` — Lookup caller's own IP (\`Cache-Control: private, no-store\`). Falls back to Cloudflare edge metadata (\`source: "cloudflare_cf"\`, \`degraded: true\`) if upstreams are unavailable.
- \`GET ${base}/api/v1/ip/:ip\` — Lookup a specified IPv4 or IPv6 literal.
- \`POST ${base}/api/v1/batch\` — Batch lookup up to ${MAX_BATCH_IPS} IP literals (max request body: ${MAX_BATCH_BODY_BYTES} bytes).
  - Request body: \`{"ips": ["8.8.8.8", "2001:4860:4860::8888"]}\`
  - Deduplicates canonical IPs, intercepts non-public IPs locally in 0ms, reuses edge cache, and fans out misses concurrently.

### Stateless Streamable HTTP MCP Endpoint
- \`POST ${base}/mcp\` — JSON-RPC 2.0 endpoint returning \`application/json\` directly (max request body: ${MAX_MCP_BODY_BYTES} bytes). \`GET /mcp\` returns \`405 Method Not Allowed\` (no SSE streams).
- Allowed RPC methods: \`initialize\`, \`ping\`, \`tools/list\`, \`tools/call\`.
- Tools:
  - \`lookup_ip\`: \`{ "ip": "<IPv4 or IPv6 literal>" }\`
  - \`batch_lookup_ips\`: \`{ "ips": ["<IP literal>", ...] }\` (1 to ${MAX_BATCH_IPS} items)

## Rules, Security & Limits
- **Strict IP literals only (zero SSRF)**: Hostnames, URLs, ports, CIDR blocks, and zone IDs are rejected with HTTP 400 / JSON-RPC -32602. No DNS resolution is ever performed.
- **IPv4-mapped IPv6**: \`::ffff:a.b.c.d\` is automatically unwrapped to canonical IPv4 \`a.b.c.d\`.
- **Non-public IPs**: RFC 1918, Loopback, CGNAT (\`100.64.0.0/10\`), Link-Local, IPv6 ULA (\`fc00::/7\`), TEST-NET, Benchmarking, Multicast, Unspecified, and reserved ranges are classified locally with \`source: "rfc_special"\`, \`is_private: true\`, and \`ip_scope\`.
- **IPv6 /64 normalization**: Public IPv6 (\`2000::/3\`) edge caching and rate-limiting normalize by \`/64\` prefix while responses always preserve the requested canonical \`/128\` \`ip\`.
- **Rate limits**: Per client IPv4 \`/32\` or IPv6 \`/64\` (~30 req/min single-IP, stricter limit on batch endpoints).

## Compliance & Attribution
- ${MAXMIND_ATTRIBUTION}
- ${COARSE_LOCATION_NOTICE}
- Edge cache TTL is strictly capped at <= 24 hours with 29-day \`db_epoch\` freshness verification per the MaxMind GeoLite2 EULA 30-day refresh requirement.
`;
}
