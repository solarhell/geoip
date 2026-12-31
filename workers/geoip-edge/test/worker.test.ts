import { createExecutionContext, env as runtimeEnv, SELF, waitOnExecutionContext } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import { MAXMIND_ATTRIBUTION, STALE_DB_AGE_SECONDS } from "../src/constants.js";
import { createWorkerHandler } from "../src/index.js";
import type { BatchLookupResponse, GeoRecord } from "../src/types.js";

const NOW_SEC = 1_767_225_600; // 2026-01-01T00:00:00Z
const FRESH_DB_EPOCH = NOW_SEC - 3 * 86_400; // 3 days old
const STALE_DB_EPOCH = NOW_SEC - STALE_DB_AGE_SECONDS - 3600; // >29 days old

class MemoryCache implements Cache {
  readonly store = new Map<string, Response>();

  async match(request: RequestInfo | URL): Promise<Response | undefined> {
    const url = typeof request === "string" ? request : request instanceof URL ? request.toString() : request.url;
    const hit = this.store.get(url);
    return hit ? hit.clone() : undefined;
  }

  async put(request: RequestInfo | URL, response: Response): Promise<void> {
    const url = typeof request === "string" ? request : request instanceof URL ? request.toString() : request.url;
    this.store.set(url, response.clone());
  }

  async delete(request: RequestInfo | URL): Promise<boolean> {
    const url = typeof request === "string" ? request : request instanceof URL ? request.toString() : request.url;
    return this.store.delete(url);
  }
}

function makeRateLimiter(limit: number) {
  const counts = new Map<string, number>();
  const limiter: RateLimit = {
    async limit({ key }: { key: string }) {
      const next = (counts.get(key) ?? 0) + 1;
      counts.set(key, next);
      return { success: next <= limit };
    },
  };
  return { limiter, counts };
}

function makeEnv(overrides?: Partial<Env> & Record<string, unknown>): Env {
  const single = makeRateLimiter(100);
  const batch = makeRateLimiter(100);
  return {
    GEOIP_R2: undefined as unknown as R2Bucket,
    EDGE_MANIFEST_PREFIX: "edge/v1",
    GEOIP_ORIGIN_PRIMARY: "https://origin-primary.internal.test",
    GEOIP_ORIGIN_SECONDARY: "https://origin-secondary.internal.test",
    GEOIP_CALLER: "geoip-worker",
    CACHE_TTL_SECONDS: "21600",
    UPSTREAM_TIMEOUT_MS: "2500",
    CORS_ALLOW_ORIGIN: "*",
    STALE_DB_MODE: "warn",
    CF_ACCESS_CLIENT_ID: "test-client-id.access",
    CF_ACCESS_CLIENT_SECRET: "test-client-secret",
    RATE_LIMITER_SINGLE: single.limiter,
    RATE_LIMITER_BATCH: batch.limiter,
    ...overrides,
  } as Env;
}

function makeWireSuccess(ip: string, overrides?: Record<string, unknown>) {
  return new Response(
    JSON.stringify({
      resolved: {
        ip,
        country: "US",
        countryName: "United States",
        region: "California",
        regionName: "California",
        city: "Mountain View",
        subdivisionCode: "US-CA",
        timezone: "America/Los_Angeles",
        latitude: 37.386,
        longitude: -122.0838,
        accuracyRadius: "1000",
        asn: "15169",
        asnOrg: "Google LLC",
        isp: "Google LLC",
        source: "maxmind_city",
        dbEdition: "GeoLite2-City",
        dbEpoch: String(FRESH_DB_EPOCH),
        isAnycast: true,
        isPrivate: false,
        ipScope: "public",
        ...overrides,
      },
    }),
    { status: 200, headers: { "Content-Type": "application/json" } },
  );
}

async function runFetch(
  handler: ExportedHandler<Env>,
  request: Request,
  env: Env,
): Promise<Response> {
  const ctx = createExecutionContext();
  const res = await handler.fetch!(request as Request<unknown, IncomingRequestCfProperties>, env, ctx);
  await waitOnExecutionContext(ctx);
  return res;
}

describe("GeoIP Edge Worker", () => {
  it("normalizes public IPv6 cache keys by /64 and restores requested /128 ip on cache hit", async () => {
    const cache = new MemoryCache();
    let upstreamCalls = 0;

    const handler = createWorkerHandler({
      cache,
      nowSec: NOW_SEC,
      fetchFn: async (_input, init) => {
        upstreamCalls++;
        const body = JSON.parse(String(init?.body)) as { ip: string };
        return makeWireSuccess(body.ip);
      },
    });
    const env = makeEnv();

    // First IPv6 in 2001:4860:4860::/64 -> cache MISS
    const res1 = await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/ip/2001:4860:4860::8888", {
        headers: { "CF-Connecting-IP": "198.51.100.10" },
      }),
      env,
    );
    expect(res1.status).toBe(200);
    expect(res1.headers.get("X-GeoIP-Cache")).toBe("MISS");
    const rec1 = (await res1.json()) as GeoRecord;
    expect(rec1.ip).toBe("2001:4860:4860::8888");
    expect(rec1.asn).toBe(15169);
    expect(rec1.accuracy_radius).toBe(1000);
    expect(rec1.attribution).toBe(MAXMIND_ATTRIBUTION);
    expect(upstreamCalls).toBe(1);

    // Verify internal cache key uses /64 prefix and stores JSON only
    const cachedKeys = Array.from(cache.store.keys());
    expect(cachedKeys).toEqual(["https://cache.internal/v1/ip/2001%3A4860%3A4860%3A%3A%2F64"]);
    const cachedEntry = cache.store.get(cachedKeys[0]!)!;
    expect(cachedEntry.headers.get("Content-Type")).toContain("application/json");
    expect(cachedEntry.headers.get("Cache-Control")).toBe("public, max-age=21600");

    // Second IPv6 in the SAME /64 -> cache HIT with restored /128 ip
    const res2 = await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/ip/2001:4860:4860:0:0:0:0:8844", {
        headers: { "CF-Connecting-IP": "198.51.100.10" },
      }),
      env,
    );
    expect(res2.status).toBe(200);
    expect(res2.headers.get("X-GeoIP-Cache")).toBe("HIT");
    const rec2 = (await res2.json()) as GeoRecord;
    expect(rec2.ip).toBe("2001:4860:4860::8844");
    expect(rec2.country).toBe("US");
    expect(upstreamCalls).toBe(1);
  });

  it("never caches negotiated HTML/Text responses (cache poisoning protection) and isolates self-IP Cache-Control", async () => {
    const cache = new MemoryCache();
    let upstreamCalls = 0;

    const handler = createWorkerHandler({
      cache,
      nowSec: NOW_SEC,
      fetchFn: async (_input, init) => {
        upstreamCalls++;
        const body = JSON.parse(String(init?.body)) as { ip: string };
        return makeWireSuccess(body.ip);
      },
    });
    const env = makeEnv();

    // 1. Self-IP GET / (browser HTML) -> must carry Cache-Control: private, no-store
    const selfHtml = await runFetch(
      handler,
      new Request("https://geoip.example.com/", {
        headers: {
          "CF-Connecting-IP": "8.8.8.8",
          Accept: "text/html,application/xhtml+xml",
        },
      }),
      env,
    );
    expect(selfHtml.status).toBe(200);
    expect(selfHtml.headers.get("Content-Type")).toContain("text/html");
    expect(selfHtml.headers.get("Cache-Control")).toBe("private, no-store");
    const htmlBody = await selfHtml.text();
    expect(htmlBody).toContain("8.8.8.8");
    expect(htmlBody).toContain("1000 km");
    expect(htmlBody).toContain(MAXMIND_ATTRIBUTION);

    // 2. Deep-link GET /?ip=8.8.8.8 with Accept: application/json -> reuses cached JSON (no second upstream call)
    const jsonRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/?ip=8.8.8.8", {
        headers: {
          "CF-Connecting-IP": "1.1.1.1",
          Accept: "application/json",
        },
      }),
      env,
    );
    expect(jsonRes.status).toBe(200);
    expect(jsonRes.headers.get("Content-Type")).toContain("application/json");
    expect(jsonRes.headers.get("X-GeoIP-Cache")).toBe("HIT");
    const jsonBody = (await jsonRes.json()) as GeoRecord;
    expect(jsonBody.ip).toBe("8.8.8.8");

    // 3. curl request on GET /?ip=8.8.8.8 -> renders concise plain text with coordinates + accuracy_radius + attribution
    const curlRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/?ip=8.8.8.8", {
        headers: {
          "CF-Connecting-IP": "1.1.1.1",
          "User-Agent": "curl/8.7.1",
          Accept: "*/*",
        },
      }),
      env,
    );
    expect(curlRes.status).toBe(200);
    expect(curlRes.headers.get("Content-Type")).toContain("text/plain");
    const textBody = await curlRes.text();
    expect(textBody).toContain("IP: 8.8.8.8");
    expect(textBody).toContain("±1000 km accuracy radius");
    expect(textBody).toContain(MAXMIND_ATTRIBUTION);
    expect(upstreamCalls).toBe(1);

    // 4. Verify caches.default ONLY ever stored normalized JSON under cache.internal
    expect(cache.store.size).toBe(1);
    const onlyCached = Array.from(cache.store.values())[0]!;
    expect(onlyCached.headers.get("Content-Type")).toContain("application/json");
  });

  it("intercepts non-public IPs locally in 0ms without upstream calls or cache writes", async () => {
    const cache = new MemoryCache();
    let upstreamCalls = 0;

    const handler = createWorkerHandler({
      cache,
      nowSec: NOW_SEC,
      fetchFn: async () => {
        upstreamCalls++;
        return makeWireSuccess("10.0.0.1");
      },
    });
    const env = makeEnv();

    const res = await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/ip/::ffff:10.0.0.1", {
        headers: { "CF-Connecting-IP": "8.8.8.8" },
      }),
      env,
    );
    expect(res.status).toBe(200);
    expect(res.headers.get("X-GeoIP-Cache")).toBe("BYPASS");
    const rec = (await res.json()) as GeoRecord;
    expect(rec.ip).toBe("10.0.0.1");
    expect(rec.source).toBe("rfc_special");
    expect(rec.is_private).toBe(true);
    expect(rec.ip_scope).toBe("private");
    expect(rec.attribution).toBe(MAXMIND_ATTRIBUTION);
    expect(upstreamCalls).toBe(0);
    expect(cache.store.size).toBe(0);
  });

  it("fails over from primary to secondary origin and passes Access + caller/purpose headers", async () => {
    const cache = new MemoryCache();
    const seenRequests: Array<{ url: string; headers: Headers }> = [];

    const handler = createWorkerHandler({
      cache,
      nowSec: NOW_SEC,
      fetchFn: async (input, init) => {
        const url = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
        const headers = new Headers(init?.headers);
        seenRequests.push({ url, headers });
        if (url.startsWith("https://origin-primary.internal.test")) {
          // Simulate Cloudflare Access 302 login redirect or 502 outage on primary
          return new Response(null, { status: 302, headers: { Location: "https://team.cloudflareaccess.com/login" } });
        }
        return makeWireSuccess("1.1.1.1", { asn: "13335", asnOrg: "Cloudflare, Inc.", isp: "Cloudflare, Inc." });
      },
    });
    const env = makeEnv();

    const res = await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/ip/1.1.1.1", {
        headers: {
          "CF-Connecting-IP": "8.8.8.8",
          Origin: "chrome-extension://abcdefghijklmnop",
        },
      }),
      env,
    );
    expect(res.status).toBe(200);
    const rec = (await res.json()) as GeoRecord;
    expect(rec.asn).toBe(13335);
    expect(seenRequests.length).toBe(2);
    expect(seenRequests[0]!.url).toBe("https://origin-primary.internal.test/geoip.v1.GeoIPService/Lookup");
    expect(seenRequests[1]!.url).toBe("https://origin-secondary.internal.test/geoip.v1.GeoIPService/Lookup");

    for (const req of seenRequests) {
      expect(req.headers.get("CF-Access-Client-Id")).toBe("test-client-id.access");
      expect(req.headers.get("CF-Access-Client-Secret")).toBe("test-client-secret");
      expect(req.headers.get("X-GeoIP-Caller")).toBe("geoip-worker");
      expect(req.headers.get("X-GeoIP-Purpose")).toBe("ext_popup");
      expect(req.headers.get("Connect-Protocol-Version")).toBe("1");
    }
  });

  it("degrades self-IP to request.cf when all origins fail, and returns 503 for specified IPs", async () => {
    const cache = new MemoryCache();
    const handler = createWorkerHandler({
      cache,
      nowSec: NOW_SEC,
      fetchFn: async () => {
        throw new Error("tunnel unreachable");
      },
    });
    const env = makeEnv();

    // 1. Self-IP GET /api/v1/ip degrades cleanly to request.cf
    const selfReq = new Request("https://geoip.example.com/api/v1/ip", {
      headers: { "CF-Connecting-IP": "8.8.4.4" },
    });
    Object.defineProperty(selfReq, "cf", {
      value: {
        country: "US",
        region: "California",
        regionCode: "CA",
        city: "San Jose",
        timezone: "America/Los_Angeles",
        latitude: "37.3382",
        longitude: "-121.8863",
        asn: 15169,
        asOrganization: "Google LLC",
      },
    });
    const selfRes = await runFetch(handler, selfReq, env);
    expect(selfRes.status).toBe(200);
    expect(selfRes.headers.get("Cache-Control")).toBe("private, no-store");
    expect(selfRes.headers.get("X-GeoIP-Degraded")).toBe("true");
    const selfBody = (await selfRes.json()) as GeoRecord;
    expect(selfBody.ip).toBe("8.8.4.4");
    expect(selfBody.source).toBe("cloudflare_cf");
    expect(selfBody.degraded).toBe(true);
    expect(selfBody.country).toBe("US");
    expect(selfBody.city).toBe("San Jose");
    expect(selfBody.asn).toBe(15169);
    expect(selfBody.attribution).toBe(MAXMIND_ATTRIBUTION);
    // Degraded fallback must never be persisted to caches.default
    expect(cache.store.size).toBe(0);

    // 2. Specified IP GET /api/v1/ip/8.8.8.8 MUST return 503 (never fake request.cf)
    const specRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/ip/8.8.8.8", {
        headers: { "CF-Connecting-IP": "8.8.4.4" },
      }),
      env,
    );
    expect(specRes.status).toBe(503);
    const specErr = (await specRes.json()) as { error: { code: string; retryable: boolean }; attribution: string };
    expect(specErr.error.code).toBe("upstream_unavailable");
    expect(specErr.error.retryable).toBe(true);
    expect(specErr.attribution).toBe(MAXMIND_ATTRIBUTION);
  });

  it("handles POST /api/v1/batch deduplication, private filtering, IPv6 /64 coalescing, cache hits, fan-out, and limits", async () => {
    const cache = new MemoryCache();
    const fetchedIps: string[] = [];

    const handler = createWorkerHandler({
      cache,
      nowSec: NOW_SEC,
      fetchFn: async (_input, init) => {
        const body = JSON.parse(String(init?.body)) as { ip: string };
        fetchedIps.push(body.ip);
        return makeWireSuccess(body.ip);
      },
    });
    const env = makeEnv();

    // Warm cache for 8.8.8.8 first
    await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/ip/8.8.8.8", {
        headers: { "CF-Connecting-IP": "1.1.1.1" },
      }),
      env,
    );
    expect(fetchedIps).toEqual(["8.8.8.8"]);

    // Batch with duplicates (8.8.8.8 + ::ffff:8.8.8.8), private (10.0.0.1), and two IPv6s in same /64
    const batchRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/batch", {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "CF-Connecting-IP": "1.1.1.1",
        },
        body: JSON.stringify({
          ips: [
            "8.8.8.8",
            "::ffff:8.8.8.8",
            "10.0.0.1",
            "2001:4860:4860::8888",
            "2001:4860:4860::8844",
          ],
        }),
      }),
      env,
    );
    expect(batchRes.status).toBe(200);
    expect(batchRes.headers.get("Cache-Control")).toBe("private, no-store");
    const batchBody = (await batchRes.json()) as BatchLookupResponse;
    expect(batchBody.summary).toEqual({
      requested: 5,
      unique: 4,
      resolved: 4,
      cache_hits: 1,
      private_local: 1,
      errors: 0,
    });
    expect(batchBody.results.map((r) => r.ip)).toEqual([
      "8.8.8.8",
      "10.0.0.1",
      "2001:4860:4860::8888",
      "2001:4860:4860::8844",
    ]);
    // Only ONE additional upstream call needed for the /64 prefix!
    expect(fetchedIps).toEqual(["8.8.8.8", "2001:4860:4860::8888"]);
    expect(batchBody.attribution).toBe(MAXMIND_ATTRIBUTION);

    // Enforce >20 IPs limit
    const tooManyRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/batch", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          ips: Array.from({ length: 21 }, (_, i) => `1.1.1.${i + 1}`),
        }),
      }),
      env,
    );
    expect(tooManyRes.status).toBe(400);

    // Enforce 4KB body limit
    const oversizedRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/batch", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ ips: ["8.8.8.8"], pad: "x".repeat(4200) }),
      }),
      env,
    );
    expect(oversizedRes.status).toBe(413);

    // Reject hostname (zero SSRF)
    const ssrfRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/batch", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ ips: ["169.254.169.254", "metadata.google.internal"] }),
      }),
      env,
    );
    expect(ssrfRes.status).toBe(400);
  });

  it("serves stateless Streamable HTTP MCP (/mcp) with strict method allowlist and /llms.txt", async () => {
    const cache = new MemoryCache();
    const seenPurposes: string[] = [];

    const handler = createWorkerHandler({
      cache,
      nowSec: NOW_SEC,
      fetchFn: async (_input, init) => {
        const headers = new Headers(init?.headers);
        seenPurposes.push(headers.get("X-GeoIP-Purpose") ?? "");
        const body = JSON.parse(String(init?.body)) as { ip: string };
        return makeWireSuccess(body.ip);
      },
    });
    const env = makeEnv();

    // GET /mcp -> 405 Method Not Allowed (no SSE)
    const getMcp = await runFetch(handler, new Request("https://geoip.example.com/mcp"), env);
    expect(getMcp.status).toBe(405);
    expect(getMcp.headers.get("Allow")).toContain("POST");

    // POST /mcp > 8KB -> 413
    const bigMcp = await runFetch(
      handler,
      new Request("https://geoip.example.com/mcp", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "ping", pad: "a".repeat(8500) }),
      }),
      env,
    );
    expect(bigMcp.status).toBe(413);

    // initialize
    const initRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/mcp", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "initialize", params: {} }),
      }),
      env,
    );
    expect(initRes.status).toBe(200);
    const initJson = (await initRes.json()) as { result: { instructions: string; serverInfo: { name: string } } };
    expect(initJson.result.serverInfo.name).toBe("solarhell-geoip");
    expect(initJson.result.instructions).toContain(MAXMIND_ATTRIBUTION);

    // ping
    const pingRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/mcp", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ jsonrpc: "2.0", id: 2, method: "ping" }),
      }),
      env,
    );
    expect(pingRes.status).toBe(200);
    expect(await pingRes.json()).toEqual({ jsonrpc: "2.0", id: 2, result: {} });

    // Non-whitelisted method -> -32601
    const deniedRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/mcp", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ jsonrpc: "2.0", id: 3, method: "resources/list" }),
      }),
      env,
    );
    expect(deniedRes.status).toBe(200);
    const deniedJson = (await deniedRes.json()) as { error: { code: number } };
    expect(deniedJson.error.code).toBe(-32601);

    // tools/list -> exposes lookup_ip & batch_lookup_ips with MaxMind attribution
    const listRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/mcp", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ jsonrpc: "2.0", id: 4, method: "tools/list" }),
      }),
      env,
    );
    const listJson = (await listRes.json()) as { result: { tools: Array<{ name: string; description: string }> } };
    expect(listJson.result.tools.map((t) => t.name)).toEqual(["lookup_ip", "batch_lookup_ips"]);
    expect(listJson.result.tools[0]!.description).toContain(MAXMIND_ATTRIBUTION);

    // tools/call lookup_ip rejects hostname (-32602)
    const badToolRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/mcp", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          jsonrpc: "2.0",
          id: 5,
          method: "tools/call",
          params: { name: "lookup_ip", arguments: { ip: "example.com" } },
        }),
      }),
      env,
    );
    const badToolJson = (await badToolRes.json()) as { error: { code: number } };
    expect(badToolJson.error.code).toBe(-32602);

    // tools/call lookup_ip succeeds and sends X-GeoIP-Purpose: mcp
    const callRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/mcp", {
        method: "POST",
        headers: { "Content-Type": "application/json", "CF-Connecting-IP": "8.8.8.8" },
        body: JSON.stringify({
          jsonrpc: "2.0",
          id: 6,
          method: "tools/call",
          params: { name: "lookup_ip", arguments: { ip: "8.8.8.8" } },
        }),
      }),
      env,
    );
    const callJson = (await callRes.json()) as { result: { structuredContent: Record<string, unknown> } };
    expect(callJson.result.structuredContent.ip).toBe("8.8.8.8");
    expect(callJson.result.structuredContent.attribution).toBe(MAXMIND_ATTRIBUTION);
    expect(callJson.result.structuredContent.location_notice).toBeTruthy();
    expect(seenPurposes).toEqual(["mcp"]);

    // tools/call batch_lookup_ips
    const batchCallRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/mcp", {
        method: "POST",
        headers: { "Content-Type": "application/json", "CF-Connecting-IP": "8.8.8.8" },
        body: JSON.stringify({
          jsonrpc: "2.0",
          id: 7,
          method: "tools/call",
          params: { name: "batch_lookup_ips", arguments: { ips: ["8.8.8.8", "192.168.1.1"] } },
        }),
      }),
      env,
    );
    const batchCallJson = (await batchCallRes.json()) as {
      result: { structuredContent: BatchLookupResponse };
    };
    expect(batchCallJson.result.structuredContent.summary.resolved).toBe(2);
    expect(batchCallJson.result.structuredContent.attribution).toBe(MAXMIND_ATTRIBUTION);

    // GET /llms.txt
    const llmsRes = await runFetch(handler, new Request("https://geoip.example.com/llms.txt"), env);
    expect(llmsRes.status).toBe(200);
    const llmsText = await llmsRes.text();
    expect(llmsText).toContain("POST https://geoip.example.com/mcp");
    expect(llmsText).toContain(MAXMIND_ATTRIBUTION);
  });

  it("supports complete CORS preflight, IPv6 /64 rate limiting, stale db_epoch compliance, and blocks internal geoipd endpoints", async () => {
    const cache = new MemoryCache();
    const singleRl = makeRateLimiter(2);
    const batchRl = makeRateLimiter(1);

    const handler = createWorkerHandler({
      cache,
      nowSec: NOW_SEC,
      fetchFn: async (_input, init) => {
        const body = JSON.parse(String(init?.body)) as { ip: string };
        return makeWireSuccess(body.ip, { dbEpoch: String(STALE_DB_EPOCH) });
      },
    });
    const env = makeEnv({
      RATE_LIMITER_SINGLE: singleRl.limiter,
      RATE_LIMITER_BATCH: batchRl.limiter,
      STALE_DB_MODE: "warn",
    });

    // 1. CORS OPTIONS preflight
    const optRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/batch", {
        method: "OPTIONS",
        headers: {
          Origin: "chrome-extension://testextensionid",
          "Access-Control-Request-Method": "POST",
          "Access-Control-Request-Headers": "Content-Type, X-GeoIP-Purpose",
        },
      }),
      env,
    );
    expect(optRes.status).toBe(204);
    expect(optRes.headers.get("Access-Control-Allow-Origin")).toBe("*");
    expect(optRes.headers.get("Access-Control-Allow-Methods")).toContain("POST");
    expect(optRes.headers.get("Access-Control-Allow-Headers")).toContain("X-GeoIP-Purpose");

    // 2. Stale db_epoch (>29 days): warns, marks db_stale=true, skips edge cache
    const staleRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/ip/8.8.8.8", {
        headers: { "CF-Connecting-IP": "2606:4700:4700::1111" },
      }),
      env,
    );
    expect(staleRes.status).toBe(200);
    expect(staleRes.headers.get("X-GeoIP-DB-Stale")).toBe("true");
    expect(staleRes.headers.get("Cache-Control")).toBe("no-store");
    const staleBody = (await staleRes.json()) as GeoRecord;
    expect(staleBody.db_stale).toBe(true);
    expect(cache.store.size).toBe(0);

    // 3. Stale db_epoch with STALE_DB_MODE=reject -> 503 circuit breaker
    const rejectRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/ip/8.8.8.8", {
        headers: { "CF-Connecting-IP": "2606:4700:4700::2222" },
      }),
      { ...env, STALE_DB_MODE: "reject" },
    );
    expect(rejectRes.status).toBe(503);

    // 4. Third request from same IPv6 /64 (different /128) hits single rate limiter (limit=2)
    const rlRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/api/v1/ip/8.8.8.8", {
        headers: { "CF-Connecting-IP": "2606:4700:4700::3333" },
      }),
      env,
    );
    expect(rlRes.status).toBe(429);
    expect(rlRes.headers.get("Retry-After")).toBe("60");
    expect(rlRes.headers.get("Access-Control-Allow-Origin")).toBe("*");
    expect(singleRl.counts.get("single:2606:4700:4700::/64")).toBe(3);

    // 5. Internal geoipd endpoints (/status, /metrics, ConnectRPC) must NEVER be exposed
    for (const forbidden of ["/status", "/metrics", "/geoip.v1.GeoIPService/Lookup"]) {
      const res = await runFetch(
        handler,
        new Request(`https://geoip.example.com${forbidden}`),
        env,
      );
      expect(res.status).toBe(404);
    }

    // 6. XSS safety on invalid ?ip= in HTML UI
    const xssRes = await runFetch(
      handler,
      new Request("https://geoip.example.com/?ip=%3Cscript%3Ealert(1)%3C%2Fscript%3E", {
        headers: {
          "CF-Connecting-IP": "1.1.1.1",
          Accept: "text/html",
        },
      }),
      makeEnv(),
    );
    expect(xssRes.status).toBe(400);
    const xssHtml = await xssRes.text();
    expect(xssHtml).not.toContain("<script>alert(1)</script>");
    expect(xssHtml).toContain("&lt;script&gt;alert(1)&lt;/script&gt;");
    expect(xssHtml).toContain(MAXMIND_ATTRIBUTION);
  });

  it("re-checks db_epoch freshness on cache read and re-fetches once cached record crosses 29 days", async () => {
    const cache = new MemoryCache();
    let upstreamCalls = 0;

    // 1. Prime cache at NOW_SEC with a DB that is 28.5 days old (fresh right now)
    const almostStaleEpoch = NOW_SEC - (STALE_DB_AGE_SECONDS - 43_200);
    const handlerDay0 = createWorkerHandler({
      cache,
      nowSec: NOW_SEC,
      fetchFn: async (_input, init) => {
        upstreamCalls++;
        const body = JSON.parse(String(init?.body)) as { ip: string };
        return makeWireSuccess(body.ip, { dbEpoch: String(almostStaleEpoch) });
      },
    });
    const env = makeEnv();

    const first = await runFetch(
      handlerDay0,
      new Request("https://geoip.example.com/api/v1/ip/8.8.8.8", {
        headers: { "CF-Connecting-IP": "1.1.1.1" },
      }),
      env,
    );
    expect(first.status).toBe(200);
    expect(first.headers.get("X-GeoIP-Cache")).toBe("MISS");
    expect(cache.store.size).toBe(1);

    // 2. Advance clock by 24h -> cached db_epoch is now 29.5 days old (>29d) -> MUST treat as cache miss & re-fetch
    const handlerDay1 = createWorkerHandler({
      cache,
      nowSec: NOW_SEC + 86_400,
      fetchFn: async (_input, init) => {
        upstreamCalls++;
        const body = JSON.parse(String(init?.body)) as { ip: string };
        return makeWireSuccess(body.ip, { dbEpoch: String(NOW_SEC + 86_400 - 3600) });
      },
    });
    const second = await runFetch(
      handlerDay1,
      new Request("https://geoip.example.com/api/v1/ip/8.8.8.8", {
        headers: { "CF-Connecting-IP": "1.1.1.1" },
      }),
      env,
    );
    expect(second.status).toBe(200);
    expect(second.headers.get("X-GeoIP-Cache")).toBe("MISS");
    expect(upstreamCalls).toBe(2);
  });

  it("runs cleanly through real Workers runtime SELF.fetch with Miniflare bindings", async () => {
    expect(runtimeEnv.RATE_LIMITER_SINGLE).toBeDefined();
    expect(runtimeEnv.RATE_LIMITER_BATCH).toBeDefined();

    const healthRes = await SELF.fetch("https://geoip.example.com/healthz");
    expect(healthRes.status).toBe(200);
    const health = (await healthRes.json()) as { status: string; service: string };
    expect(health.status).toBe("ok");
    expect(health.service).toBe("geoip-edge");

    const rfcRes = await SELF.fetch("https://geoip.example.com/api/v1/ip/100.64.0.1", {
      headers: { "CF-Connecting-IP": "203.0.113.5" },
    });
    expect(rfcRes.status).toBe(200);
    const rfc = (await rfcRes.json()) as GeoRecord;
    expect(rfc.source).toBe("rfc_special");
    expect(rfc.ip_scope).toBe("cgnat");
    expect(rfc.is_private).toBe(true);

    const mcpGetRes = await SELF.fetch("https://geoip.example.com/mcp");
    expect(mcpGetRes.status).toBe(405);

    const llmsRes = await SELF.fetch("https://geoip.example.com/llms.txt");
    expect(llmsRes.status).toBe(200);
    expect(await llmsRes.text()).toContain(MAXMIND_ATTRIBUTION);
  });
});
