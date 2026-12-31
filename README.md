# geoip

Minimalist, control-plane-free GeoIP base data service: **stateless publisher (GitHub Actions or self-hosted) + content-addressed OSS/S3 mirrors + per-host `geoipd` UDS sidecar (ConnectRPC v2) + zero-dependency Go client**.

## Architecture

```text
Upstream DBs (MaxMind GeoLite2 via License OR Open GitHub Mirror + ip2region)
      │
      ▼  (GitHub Actions + Cloudflare Cron, OR self-hosted systemd timer)
[geoip-publisher]  ── validates, zstd-compresses, deduplicates by sha256 ──▶  [OSS / S3 Mirrors]
                                                                              ├── index.json
                                                                              ├── history/<revision>.json
                                                                              └── objects/<sha256>.zst
                                                                                     │
                                                                                     ▼  (poll every 5m)
                                                                              [geoipd sidecar per host]
                                                                               ├── UDS /run/geoip/geoipd.sock
                                                                               └── loopback 127.0.0.1:9089 (/metrics)
```

### Authoritative Resolution Chain

1. **Non-public IPs** (RFC 1918, ULA, loopback, CGNAT `100.64.0.0/10`, link-local, multicast, unspecified) immediately return `is_private=true`, `ip_scope`, `source="rfc_special"`.
2. **Public IPs** query `maxmind_city` first, falling back to `maxmind_country` for country and enriching ASN/org from `maxmind_asn`.
3. **CN supplement**: when country is `CN` (or MaxMind has no match), `ip2region` enriches Chinese province/city/ISP and `Asia/Shanghai` timezone fallback.

## HTTP / ConnectRPC API

Proto: [`proto/geoip/v1/geoip.proto`](proto/geoip/v1/geoip.proto) (Buf v2 Local generation into `gen/`).

- `POST /geoip.v1.GeoIPService/Lookup` — Single-IP lookup (Connect JSON/Proto, gRPC, gRPC-Web over h2c).
  - **Caller observability headers**:
    - `X-GeoIP-Caller`: calling service name (e.g. `auth-service`, `api-backend`, `fetch-gateway`)
    - `X-GeoIP-Purpose`: low-cardinality use case (e.g. `login_audit`, `login_session`, `egress_timezone`)
    - Sanitized to `[a-z0-9_-]{1,32}` (defaults to `unknown`), capped at 64 distinct pairs per instance (`other` overflow bucket) to prevent Prometheus cardinality explosion.
- `GET /healthz` — Liveness & loaded source count (`503` when 0 sources loaded).
- `GET /status` — Loaded sources (`build_epoch`), per-caller query/error summary (`callers`), and OSS sync status (`revision`, `consecutive_failures`).
- `GET /metrics` — Prometheus metrics including `geoip_caller_queries_total{caller,purpose}`, `geoip_caller_errors_total{caller,purpose,code}`, `geoip_db_build_epoch`, and `geoip_sync_revision_info{bucket,revision}`.

### Quick UDS Test

```bash
curl -sS --unix-socket /run/geoip/geoipd.sock http://localhost/geoip.v1.GeoIPService/Lookup \
  -H 'Content-Type: application/json' -H 'Connect-Protocol-Version: 1' \
  -H 'X-GeoIP-Caller: cli' -H 'X-GeoIP-Purpose: manual_check' \
  -d '{"ip":"8.8.8.8"}'

curl -sS --unix-socket /run/geoip/geoipd.sock http://localhost/status
curl -sS http://127.0.0.1:9089/metrics
```

## Client SDKs (`sdks/`)

Official lightweight client SDKs live under [`sdks/`](sdks/), sharing identical semantics: mandatory `caller`/`purpose` observability headers (`[a-z0-9_-]{1,32}`), bounded TTL caching, and `WithPurpose` / `with_purpose` derivation.

### Go SDK (`github.com/solarhell/geoip/sdks/go`)

Zero third-party dependencies (Go standard library only), package name `geoipclient`:

```bash
go get github.com/solarhell/geoip/sdks/go@v1.0.0
```

```go
import geoipclient "github.com/solarhell/geoip/sdks/go"

c, err := geoipclient.New(geoipclient.Config{
    Endpoint: "unix:///run/geoip/geoipd.sock",
    Caller:   "api-backend",
    Purpose:  "login_session",
})
if err != nil {
    return err
}
defer c.Close()

if res, ok := c.Lookup(ctx, "8.8.8.8"); ok {
    fmt.Println(geoipclient.FormatLocation(res), res.ASN, res.ASNOrg)
}
```

### Rust SDK (`sdks/rust`, crate `geoip-client`)

Minimal dependencies (`tokio`, `serde`, `serde_json` — native async UDS & HTTP without heavy HTTP stacks):

```toml
[dependencies]
geoip-client = { git = "https://github.com/solarhell/geoip", tag = "sdks/rust/v0.1.0" }
```

```rust
use geoip_client::{Client, Config, format_location};

let client = Client::new(Config::new(
    "unix:///run/geoip/geoipd.sock",
    "fetch-gateway",
    "egress_timezone",
))?;

if let Some(res) = client.lookup_fail_open("8.8.8.8").await {
    println!("{} {} {}", format_location(&res), res.timezone, res.asn);
}
```

## Database Updates & Publishing

`bin/update-sources.sh` + `geoip-publisher` work identically in **GitHub Actions** and **self-hosted servers**, using a **freshest-wins + never-downgrade** pipeline:

- **Combine all sources freely**: configure official MaxMind credentials (`GEOIP_CONF` or `MAXMIND_ACCOUNT_ID` + `MAXMIND_LICENSE_KEY`) **and/or** any number of open-source GitHub mirrors (`MMDB_MIRROR_BASES` / `MMDB_CITY_URLS` / `MMDB_COUNTRY_URLS` / `MMDB_ASN_URLS`).
- **Freshest valid `build_epoch` wins**: `update-sources.sh` fetches each source into its own candidate directory (with per-URL ETag caching) and runs `geoip-publisher --select-best`, which validates every `.mmdb` and installs the valid candidate with the **highest `build_epoch`** (tie-breaking in favor of official MaxMind). Corrupt or stale mirrors are automatically ignored.
- **Monotonic & carry-forward OSS guard**: before updating `index.json`, `geoip-publisher` compares every artifact against the live OSS `index.json` — refusing to downgrade any MMDB to an older `build_epoch` (unless `--allow-downgrade` or `--rollback <revision>` is explicitly passed) and carrying forward live remote entries if a stateless runner temporarily fails to fetch an optional file such as `ip2region`.
- **ip2region**: fetched from `IP2REGION_BASES` (comma- or newline-separated fallback list, defaulting to `lionsoul2014/ip2region` master); set `ENABLE_IP2REGION=false` to disable.

### Option A: GitHub Actions (+ Cloudflare Cron)

1. Configure repository **Secrets** (never commit buckets or keys to the repo):
   - `GEOIP_PUBLISHER_CONFIG_TOML`: contents of `publisher.toml` (with `data_dir = "/tmp/geoip-data"` and one or more `[[oss_targets]]`)
   - `GEOIP_PUBLISHER_ENV`: optional `KEY=VALUE` lines for OSS target credentials referenced by `access_key_id_env` / `access_key_secret_env`
   - Official MaxMind mode: `MAXMIND_ACCOUNT_ID` + `MAXMIND_LICENSE_KEY` (Secrets); **or** open mirror mode: `MMDB_MIRROR_BASE` (Repository Variable)
2. Run `.github/workflows/publish.yml` via **Actions → Run workflow** (also supports one-click `rollback_revision`).
3. Optional: deploy [`examples/cloudflare-cron/`](examples/cloudflare-cron/) so the daily trigger is never auto-paused after 60 days without commits.

### Option B: Self-Hosted Publisher (systemd)

Templates: [`etc/publisher.example.toml`](etc/publisher.example.toml), [`etc/GeoIP.conf.example`](etc/GeoIP.conf.example), [`systemd/geoip-publish.service`](systemd/geoip-publish.service), [`systemd/geoip-publish.timer`](systemd/geoip-publish.timer).

```bash
geoip-publisher --check-config --config /etc/geoip/publisher.toml
geoip-publisher --dry-run --config /etc/geoip/publisher.toml
geoip-publisher --config /etc/geoip/publisher.toml --rollback <revision>
```

## Query Node Sidecar (`geoipd`)

Templates: [`etc/service.example.toml`](etc/service.example.toml), [`systemd/geoipd.socket`](systemd/geoipd.socket), [`systemd/geoipd.service`](systemd/geoipd.service).

```bash
geoipd --check-config --config /etc/geoip/service.toml
systemctl daemon-reload
systemctl enable --now geoipd.socket geoipd.service
systemctl reload geoipd.service  # SIGHUP hot-reload
```

## Edge Lookup Worker (`workers/geoip-edge/`) — Pure Cloudflare (Zero VPS)

Live demo & public API: **https://geoip.solarhell.com**

For open-source self-hosting with **zero servers and zero Cloudflare Tunnel**, `geoip-publisher --publish-edge-r2` compiles authoritative MaxMind GeoLite2 + `ip2region` databases into compact, content-addressed **GEOS v1** binary shards in Cloudflare R2 (`edge/v1/manifest.json` + `edge/v1/shards/*.bin.gz`, ~63 MB total), served directly by [`workers/geoip-edge/`](workers/geoip-edge/):

- **Web Playground UI & Content Negotiation**: `GET /` (visitor's own IP, `Cache-Control: private, no-store`), `GET /?ip=8.8.8.8` deep-links, quick-try sample chips, HTML / JSON / `curl` plain-text output, and copyable API/MCP snippets.
- **CORS-enabled REST API**: `GET /api/v1/ip`, `GET /api/v1/ip/:ip`, and `POST /api/v1/batch` (max 4 KB / 20 IPs with deduplication, local 0 ms RFC-special classification, IPv6 `/64` cache coalescing, and memoized R2 shard reads).
- **Agent & MCP Support**: stateless Streamable HTTP `POST /mcp` (`initialize` / `ping` / `tools/list` / `tools/call` exposing `lookup_ip` and `batch_lookup_ips`) and `GET /llms.txt`.
- **Optional `geoipd` Fallback**: supports optional `GEOIP_ORIGIN_PRIMARY` / `GEOIP_ORIGIN_SECONDARY` origins (Bearer token or Cloudflare Access) if you also run `geoipd` sidecars.

See [`workers/geoip-edge/README.md`](workers/geoip-edge/README.md) for the 5-minute pure-Cloudflare setup (R2 bucket + GitHub Actions Secrets + `wrangler deploy`) and `HTTP-Status` v2.0 extension integration details.

## Development

```bash
just proto   # buf format / lint / generate (Buf v2 Local)
just check   # go vet + go test -race + go build (root + client/)
just build   # build bin/geoipd and bin/geoip-publisher
```

## License & Data Attribution

- Code: MIT License ([`LICENSE`](LICENSE)).
- GeoLite2 databases: MaxMind GeoLite2 EULA + CC BY-SA 4.0 (see [`NOTICE.md`](NOTICE.md)).
- ip2region: see upstream `lionsoul2014/ip2region` license.
