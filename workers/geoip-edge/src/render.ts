import { COARSE_LOCATION_NOTICE, MAXMIND_ATTRIBUTION } from "./constants.js";
import type { CacheStatus, GeoRecord } from "./types.js";

function escapeHtml(input: string): string {
  return input
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;")
    .replaceAll("'", "&#39;");
}

function formatLocationLine(record: GeoRecord): string {
  const parts: string[] = [];
  if (record.city) {
    const cityLabel =
      record.city_name_zh && record.city_name_zh !== record.city
        ? `${record.city} (${record.city_name_zh})`
        : record.city;
    parts.push(cityLabel);
  }
  const region = record.region_name || record.region;
  if (region && region !== record.city) {
    parts.push(region);
  }
  if (record.country_name) {
    parts.push(record.country ? `${record.country_name} (${record.country})` : record.country_name);
  } else if (record.country) {
    parts.push(record.country);
  }
  return parts.join(", ") || "-";
}

function formatCoordinatesText(record: GeoRecord): string {
  if (record.latitude === null || record.longitude === null) {
    return "";
  }
  const lat = record.latitude.toFixed(4);
  const lon = record.longitude.toFixed(4);
  const radius =
    record.accuracy_radius !== null
      ? ` (±${record.accuracy_radius} km accuracy radius)`
      : " (coarse city-level estimate)";
  return `${lat}, ${lon}${radius}`;
}

function formatEpochIso(epoch: number | null): string {
  if (epoch === null || !Number.isFinite(epoch) || epoch <= 0) {
    return "-";
  }
  return new Date(epoch * 1000).toISOString();
}

export function renderPlainText(record: GeoRecord, isSelf: boolean): string {
  const lines: string[] = [];
  lines.push(`IP: ${record.ip}${isSelf ? " (your IP)" : ""}`);
  lines.push(`Scope: ${record.ip_scope}${record.is_private ? " (non-public)" : ""}`);

  if (!record.is_private) {
    lines.push(`Location: ${formatLocationLine(record)}`);
    if (record.subdivision_code) {
      lines.push(`Subdivision: ${record.subdivision_code}`);
    }
    if (record.timezone) {
      lines.push(`Timezone: ${record.timezone}`);
    }
    if (record.asn !== null || record.asn_org || record.isp) {
      const asnPart = record.asn !== null ? `AS${record.asn}` : "";
      const orgPart = record.isp || record.asn_org;
      lines.push(`Network: ${[asnPart, orgPart].filter(Boolean).join(" ")}`);
    }
    const coords = formatCoordinatesText(record);
    if (coords) {
      lines.push(`Coordinates: ${coords}`);
      lines.push(`Location Note: ${COARSE_LOCATION_NOTICE}`);
    }
    if (record.is_anycast) {
      lines.push("Anycast: true");
    }
  }

  lines.push(
    `Source: ${record.source}${record.db_edition ? ` (${record.db_edition})` : ""}${record.degraded ? " [degraded]" : ""}${record.db_stale ? " [db_stale]" : ""}`,
  );
  lines.push(`Attribution: ${MAXMIND_ATTRIBUTION}`);
  return `${lines.join("\n")}\n`;
}

export function renderPlainTextError(code: string, message: string): string {
  return `Error (${code}): ${message}\nAttribution: ${MAXMIND_ATTRIBUTION}\n`;
}

export interface HtmlPageOptions {
  origin: string;
  queryIp?: string;
  isSelf: boolean;
  record?: GeoRecord;
  cacheStatus?: CacheStatus;
  error?: {
    status: number;
    code: string;
    message: string;
  };
}

export const HTML_SECURITY_HEADERS: Record<string, string> = {
  "Content-Type": "text/html; charset=utf-8",
  "X-Content-Type-Options": "nosniff",
  "Referrer-Policy": "no-referrer",
  "X-Frame-Options": "DENY",
  "Content-Security-Policy":
    "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'",
};

export function renderHtmlPage(opts: HtmlPageOptions): string {
  const inputVal = opts.queryIp ?? opts.record?.ip ?? "";
  const titleIp = opts.record?.ip ?? (opts.queryIp ? opts.queryIp : "IP Lookup");
  const title = `${titleIp} · GeoIP Edge`;
  const apiLink = opts.record
    ? opts.isSelf
      ? "/api/v1/ip"
      : `/api/v1/ip/${encodeURIComponent(opts.record.ip)}`
    : "/api/v1/ip";

  const badges: string[] = [];
  if (opts.record) {
    if (opts.isSelf) {
      badges.push(`<span class="badge badge-accent">Your IP</span>`);
    }
    if (opts.record.is_private) {
      badges.push(`<span class="badge badge-warn">RFC Special · ${escapeHtml(opts.record.ip_scope)}</span>`);
    } else {
      badges.push(`<span class="badge badge-ok">Public</span>`);
    }
    if (opts.record.is_anycast) {
      badges.push(`<span class="badge badge-muted">Anycast</span>`);
    }
    if (opts.record.degraded) {
      badges.push(`<span class="badge badge-warn">Degraded · Cloudflare CF</span>`);
    }
    if (opts.record.db_stale) {
      badges.push(`<span class="badge badge-danger">DB Stale (&gt;29d)</span>`);
    }
    if (opts.cacheStatus) {
      badges.push(`<span class="badge badge-muted">Edge Cache: ${escapeHtml(opts.cacheStatus)}</span>`);
    }
  }

  let bodySection = "";
  if (opts.error) {
    bodySection = `
      <section class="card error-card" role="alert">
        <div class="card-kicker">HTTP ${opts.error.status} · ${escapeHtml(opts.error.code)}</div>
        <h2>Lookup unavailable</h2>
        <p>${escapeHtml(opts.error.message)}</p>
      </section>
    `;
  } else if (opts.record) {
    const r = opts.record;
    const coordsText = formatCoordinatesText(r);
    const jsonPayload = escapeHtml(JSON.stringify(r, null, 2));
    const deepLink = `${opts.origin}/?ip=${encodeURIComponent(r.ip)}`;

    const degradedBanner = r.degraded
      ? `<div class="notice notice-warn"><strong>Degraded mode:</strong> Upstream <code>geoipd</code> nodes are temporarily unreachable. Showing basic edge metadata from Cloudflare (<code>source: "cloudflare_cf"</code>).</div>`
      : "";
    const staleBanner = r.db_stale
      ? `<div class="notice notice-danger"><strong>Database freshness warning:</strong> Upstream database build timestamp is older than 29 days.</div>`
      : "";

    const geoRows = r.is_private
      ? `
        <div class="kv"><span>Scope</span><strong>${escapeHtml(r.ip_scope)}</strong></div>
        <div class="kv"><span>Classification</span><strong>Non-public / RFC Special (local 0ms response)</strong></div>
      `
      : `
        <div class="kv"><span>Location</span><strong>${escapeHtml(formatLocationLine(r))}</strong></div>
        <div class="kv"><span>Country</span><strong>${escapeHtml(r.country_name ? `${r.country_name} (${r.country})` : r.country || "-")}</strong></div>
        <div class="kv"><span>Region</span><strong>${escapeHtml(r.region_name || r.region || "-")}${r.subdivision_code ? ` <code>${escapeHtml(r.subdivision_code)}</code>` : ""}</strong></div>
        <div class="kv"><span>City</span><strong>${escapeHtml(r.city || "-")}${r.city_name_zh && r.city_name_zh !== r.city ? ` (${escapeHtml(r.city_name_zh)})` : ""}</strong></div>
        <div class="kv"><span>Timezone</span><strong>${escapeHtml(r.timezone || "-")}</strong></div>
      `;

    const netRows = r.is_private
      ? `<div class="kv"><span>Routing</span><strong>Not globally routable</strong></div>`
      : `
        <div class="kv"><span>ASN</span><strong>${r.asn !== null ? `AS${r.asn}` : "-"}</strong></div>
        <div class="kv"><span>Organization</span><strong>${escapeHtml(r.asn_org || "-")}</strong></div>
        <div class="kv"><span>ISP</span><strong>${escapeHtml(r.isp || "-")}</strong></div>
        <div class="kv"><span>Anycast</span><strong>${r.is_anycast ? "Yes" : "No"}</strong></div>
      `;

    const coordsCard = coordsText
      ? `
        <section class="card">
          <h3>Approximate Coordinates</h3>
          <div class="kv"><span>Lat / Lon</span><strong><code>${escapeHtml(coordsText)}</code></strong></div>
          <div class="kv"><span>Accuracy Radius</span><strong>${r.accuracy_radius !== null ? `${r.accuracy_radius} km` : "Coarse city-level"}</strong></div>
          <p class="hint">${escapeHtml(COARSE_LOCATION_NOTICE)}</p>
        </section>
      `
      : "";

    bodySection = `
      ${degradedBanner}
      ${staleBanner}
      <section class="hero card">
        <div class="hero-top">
          <div>
            <div class="card-kicker">Canonical IP Address</div>
            <h2 class="ip-heading"><code>${escapeHtml(r.ip)}</code></h2>
          </div>
          <div class="actions">
            <a class="btn btn-secondary" href="${escapeHtml(apiLink)}">JSON API</a>
            <button type="button" class="btn btn-secondary" id="copy-link-btn" data-copy="${escapeHtml(deepLink)}">Copy Link</button>
            <button type="button" class="btn btn-secondary" id="copy-json-btn">Copy JSON</button>
          </div>
        </div>
        <div class="badges">${badges.join("")}</div>
      </section>

      <div class="grid">
        <section class="card">
          <h3>Geolocation</h3>
          ${geoRows}
        </section>
        <section class="card">
          <h3>Network &amp; Autonomous System</h3>
          ${netRows}
        </section>
        ${coordsCard}
        <section class="card">
          <h3>Source Metadata</h3>
          <div class="kv"><span>Source</span><strong><code>${escapeHtml(r.source)}</code></strong></div>
          <div class="kv"><span>DB Edition</span><strong>${escapeHtml(r.db_edition || "-")}</strong></div>
          <div class="kv"><span>DB Build Time</span><strong>${escapeHtml(formatEpochIso(r.db_epoch))}</strong></div>
          <div class="kv"><span>Degraded</span><strong>${r.degraded ? "true" : "false"}</strong></div>
        </section>
      </div>

      <details class="card raw-json">
        <summary>Raw JSON Response</summary>
        <pre id="raw-json-pre"><code>${jsonPayload}</code></pre>
      </details>
    `;
  }

  return `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <meta name="color-scheme" content="light dark">
  <title>${escapeHtml(title)}</title>
  <style>
    :root {
      --bg: #f8fafc;
      --surface: #ffffff;
      --border: #e2e8f0;
      --text: #0f172a;
      --muted: #475569;
      --accent: #2563eb;
      --accent-soft: #eff6ff;
      --ok-bg: #ecfdf5;
      --ok-fg: #065f46;
      --warn-bg: #fffbeb;
      --warn-fg: #92400e;
      --danger-bg: #fef2f2;
      --danger-fg: #991b1b;
      --code-bg: #f1f5f9;
      --radius: 12px;
    }
    @media (prefers-color-scheme: dark) {
      :root {
        --bg: #0b1120;
        --surface: #111827;
        --border: #1f2937;
        --text: #f8fafc;
        --muted: #94a3b8;
        --accent: #60a5fa;
        --accent-soft: #1e293b;
        --ok-bg: #064e3b;
        --ok-fg: #a7f3d0;
        --warn-bg: #451a03;
        --warn-fg: #fde68a;
        --danger-bg: #450a0a;
        --danger-fg: #fecaca;
        --code-bg: #1e293b;
      }
    }
    * { box-sizing: border-box; }
    body {
      margin: 0;
      font-family: ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
      background: var(--bg);
      color: var(--text);
      line-height: 1.5;
    }
    .wrap {
      max-width: 920px;
      margin: 0 auto;
      padding: 24px 16px 40px;
    }
    header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 12px;
      margin-bottom: 18px;
    }
    .brand {
      font-weight: 700;
      font-size: 1.1rem;
      text-decoration: none;
      color: var(--text);
    }
    nav {
      display: flex;
      gap: 14px;
      font-size: 0.9rem;
    }
    nav a {
      color: var(--muted);
      text-decoration: none;
    }
    nav a:hover { color: var(--accent); text-decoration: underline; }
    .search-form {
      display: flex;
      gap: 8px;
      margin-bottom: 10px;
    }
    .quick-chips {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 6px;
      margin-bottom: 18px;
      font-size: 0.82rem;
    }
    .quick-chips span { color: var(--muted); margin-right: 2px; }
    .chip {
      display: inline-flex;
      align-items: center;
      padding: 3px 10px;
      border-radius: 999px;
      border: 1px solid var(--border);
      background: var(--surface);
      color: var(--text);
      text-decoration: none;
      font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
      font-size: 0.78rem;
    }
    .chip:hover { border-color: var(--accent); color: var(--accent); }
    .snippet-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(260px, 1fr));
      gap: 12px;
      margin-top: 12px;
    }
    .snippet-box {
      background: var(--code-bg);
      border-radius: 8px;
      padding: 10px 12px;
    }
    .snippet-head {
      display: flex;
      justify-content: space-between;
      align-items: center;
      margin-bottom: 6px;
      font-size: 0.8rem;
      color: var(--muted);
      font-weight: 600;
    }
    .snippet-box pre {
      margin: 0;
      padding: 0;
      background: none;
      font-size: 0.78rem;
      white-space: pre-wrap;
      word-break: break-all;
    }
    .btn-mini {
      padding: 2px 8px;
      font-size: 0.74rem;
      border-radius: 6px;
    }
    .search-form input {
      flex: 1;
      min-width: 0;
      padding: 10px 14px;
      border-radius: 10px;
      border: 1px solid var(--border);
      background: var(--surface);
      color: var(--text);
      font-size: 0.98rem;
      font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
    }
    .btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      padding: 9px 14px;
      border-radius: 10px;
      border: 1px solid var(--border);
      background: var(--accent);
      color: #ffffff;
      font-size: 0.9rem;
      font-weight: 600;
      text-decoration: none;
      cursor: pointer;
    }
    .btn-secondary {
      background: var(--surface);
      color: var(--text);
    }
    .btn-secondary:hover { border-color: var(--accent); }
    .card {
      background: var(--surface);
      border: 1px solid var(--border);
      border-radius: var(--radius);
      padding: 18px;
      margin-bottom: 14px;
    }
    .card-kicker {
      font-size: 0.78rem;
      text-transform: uppercase;
      letter-spacing: 0.05em;
      color: var(--muted);
      margin-bottom: 4px;
    }
    .hero-top {
      display: flex;
      flex-wrap: wrap;
      align-items: flex-start;
      justify-content: space-between;
      gap: 12px;
    }
    .ip-heading {
      margin: 0;
      font-size: 1.55rem;
      word-break: break-all;
    }
    .actions { display: flex; flex-wrap: wrap; gap: 8px; }
    .badges { display: flex; flex-wrap: wrap; gap: 8px; margin-top: 12px; }
    .badge {
      display: inline-block;
      padding: 2px 10px;
      border-radius: 999px;
      font-size: 0.8rem;
      font-weight: 600;
    }
    .badge-accent { background: var(--accent-soft); color: var(--accent); }
    .badge-ok { background: var(--ok-bg); color: var(--ok-fg); }
    .badge-warn { background: var(--warn-bg); color: var(--warn-fg); }
    .badge-danger { background: var(--danger-bg); color: var(--danger-fg); }
    .badge-muted { background: var(--code-bg); color: var(--muted); }
    .grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(280px, 1fr));
      gap: 14px;
    }
    .grid .card { margin-bottom: 0; }
    h3 { margin: 0 0 10px; font-size: 0.98rem; }
    .kv {
      display: flex;
      justify-content: space-between;
      gap: 12px;
      padding: 6px 0;
      border-bottom: 1px solid var(--border);
      font-size: 0.92rem;
    }
    .kv:last-of-type { border-bottom: none; }
    .kv span { color: var(--muted); flex-shrink: 0; }
    .kv strong { text-align: right; word-break: break-word; font-weight: 600; }
    code {
      background: var(--code-bg);
      padding: 1px 5px;
      border-radius: 6px;
      font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
      font-size: 0.9em;
    }
    pre {
      margin: 12px 0 0;
      padding: 12px;
      overflow-x: auto;
      background: var(--code-bg);
      border-radius: 8px;
      font-size: 0.84rem;
    }
    pre code { background: none; padding: 0; }
    .notice {
      padding: 12px 14px;
      border-radius: 10px;
      margin-bottom: 14px;
      font-size: 0.9rem;
    }
    .notice-warn { background: var(--warn-bg); color: var(--warn-fg); }
    .notice-danger { background: var(--danger-bg); color: var(--danger-fg); }
    .error-card h2 { margin: 4px 0 8px; }
    .hint {
      margin: 10px 0 0;
      font-size: 0.82rem;
      color: var(--muted);
    }
    .raw-json { margin-top: 14px; }
    .raw-json summary { cursor: pointer; font-weight: 600; font-size: 0.92rem; }
    footer {
      margin-top: 26px;
      padding-top: 16px;
      border-top: 1px solid var(--border);
      font-size: 0.82rem;
      color: var(--muted);
    }
    footer a { color: var(--accent); }
  </style>
</head>
<body>
  <div class="wrap">
    <header>
      <a class="brand" href="/">GeoIP Edge Lookup</a>
      <nav>
        <a href="/">My IP</a>
        <a href="/api/v1/ip">REST API</a>
        <a href="/llms.txt">llms.txt &amp; MCP</a>
      </nav>
    </header>

    <form class="search-form" method="get" action="/">
      <input
        type="text"
        name="ip"
        value="${escapeHtml(inputVal)}"
        placeholder="Enter an IPv4 or IPv6 literal (e.g. 8.8.8.8 or 2001:4860:4860::8888)"
        aria-label="IP address"
        autocomplete="off"
        spellcheck="false"
      >
      <button type="submit" class="btn">Lookup</button>
    </form>

    <div class="quick-chips" aria-label="Sample IP lookups">
      <span>Try:</span>
      <a class="chip" href="/">My IP</a>
      <a class="chip" href="/?ip=8.8.8.8">8.8.8.8</a>
      <a class="chip" href="/?ip=1.1.1.1">1.1.1.1</a>
      <a class="chip" href="/?ip=114.114.114.114">114.114.114.114</a>
      <a class="chip" href="/?ip=2001%3A4860%3A4860%3A%3A8888">2001:4860:4860::8888</a>
      <a class="chip" href="/?ip=10.0.0.1">10.0.0.1 (RFC)</a>
    </div>

    ${bodySection}

    <section class="card">
      <h3>Quick API &amp; Agent Usage</h3>
      <div class="snippet-grid">
        <div class="snippet-box">
          <div class="snippet-head">
            <span>cURL / Plain Text</span>
            <button type="button" class="btn btn-secondary btn-mini copy-snippet">Copy</button>
          </div>
          <pre><code>curl -sS ${escapeHtml(opts.origin)}/?ip=${escapeHtml(opts.record?.ip || "8.8.8.8")}</code></pre>
        </div>
        <div class="snippet-box">
          <div class="snippet-head">
            <span>REST API (Single)</span>
            <button type="button" class="btn btn-secondary btn-mini copy-snippet">Copy</button>
          </div>
          <pre><code>curl -sS ${escapeHtml(opts.origin)}/api/v1/ip/${escapeHtml(opts.record?.ip || "8.8.8.8")}</code></pre>
        </div>
        <div class="snippet-box">
          <div class="snippet-head">
            <span>REST API (Batch ≤20)</span>
            <button type="button" class="btn btn-secondary btn-mini copy-snippet">Copy</button>
          </div>
          <pre><code>curl -sS -X POST ${escapeHtml(opts.origin)}/api/v1/batch -H 'Content-Type: application/json' -d '{"ips":["8.8.8.8","1.1.1.1","10.0.0.1"]}'</code></pre>
        </div>
        <div class="snippet-box">
          <div class="snippet-head">
            <span>Stateless MCP (JSON-RPC)</span>
            <button type="button" class="btn btn-secondary btn-mini copy-snippet">Copy</button>
          </div>
          <pre><code>curl -sS -X POST ${escapeHtml(opts.origin)}/mcp -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'</code></pre>
        </div>
      </div>
    </section>

    <footer>
      <p>${escapeHtml(MAXMIND_ATTRIBUTION)} (<a href="https://www.maxmind.com" rel="noopener noreferrer">maxmind.com</a>)</p>
      <p>${escapeHtml(COARSE_LOCATION_NOTICE)}</p>
    </footer>
  </div>
  <script>
    (() => {
      const linkBtn = document.getElementById("copy-link-btn");
      if (linkBtn) {
        linkBtn.addEventListener("click", async () => {
          try {
            await navigator.clipboard.writeText(linkBtn.dataset.copy || window.location.href);
            linkBtn.textContent = "Copied!";
            setTimeout(() => { linkBtn.textContent = "Copy Link"; }, 1500);
          } catch {}
        });
      }
      const jsonBtn = document.getElementById("copy-json-btn");
      const jsonPre = document.getElementById("raw-json-pre");
      if (jsonBtn && jsonPre) {
        jsonBtn.addEventListener("click", async () => {
          try {
            await navigator.clipboard.writeText(jsonPre.textContent || "");
            jsonBtn.textContent = "Copied!";
            setTimeout(() => { jsonBtn.textContent = "Copy JSON"; }, 1500);
          } catch {}
        });
      }
      document.querySelectorAll(".copy-snippet").forEach((btn) => {
        btn.addEventListener("click", async () => {
          const code = btn.closest(".snippet-box")?.querySelector("code")?.textContent || "";
          try {
            await navigator.clipboard.writeText(code);
            btn.textContent = "Copied!";
            setTimeout(() => { btn.textContent = "Copy"; }, 1500);
          } catch {}
        });
      });
    })();
  </script>
</body>
</html>`;
}
