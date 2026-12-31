import { env as runtimeEnv, SELF } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import { MAXMIND_ATTRIBUTION } from "../src/constants.js";
import { parseIpLiteral } from "../src/ip.js";
import { computeV4BucketKey, computeV6BucketKey, type EdgeManifest } from "../src/r2-shard.js";
import type { BatchLookupResponse, GeoRecord } from "../src/types.js";

async function gzipBytes(raw: Uint8Array): Promise<ArrayBuffer> {
  const stream = new Blob([raw]).stream().pipeThrough(new CompressionStream("gzip"));
  return new Response(stream).arrayBuffer();
}

function encodeGeosV4(
  ranges: Array<{ start: string; end: string; recIdx: number }>,
  dict: unknown[][],
): Uint8Array {
  const dictBytes = new TextEncoder().encode(JSON.stringify(dict));
  const out = new Uint8Array(16 + ranges.length * 12 + dictBytes.byteLength);
  const view = new DataView(out.buffer);
  view.setUint32(0, 0x47454f53, false); // "GEOS"
  view.setUint8(4, 1);
  view.setUint8(5, 4);
  view.setUint32(8, ranges.length, false);
  view.setUint32(12, dictBytes.byteLength, false);

  let off = 16;
  for (const r of ranges) {
    const s = parseIpLiteral(r.start)!.ipv4Int!;
    const e = parseIpLiteral(r.end)!.ipv4Int!;
    view.setUint32(off, s, false);
    view.setUint32(off + 4, e, false);
    view.setUint32(off + 8, r.recIdx, false);
    off += 12;
  }
  out.set(dictBytes, off);
  return out;
}

function encodeGeosV6(
  ranges: Array<{ start: string; end: string; recIdx: number }>,
  dict: unknown[][],
): Uint8Array {
  const dictBytes = new TextEncoder().encode(JSON.stringify(dict));
  const out = new Uint8Array(16 + ranges.length * 36 + dictBytes.byteLength);
  const view = new DataView(out.buffer);
  view.setUint32(0, 0x47454f53, false); // "GEOS"
  view.setUint8(4, 1);
  view.setUint8(5, 16);
  view.setUint32(8, ranges.length, false);
  view.setUint32(12, dictBytes.byteLength, false);

  let off = 16;
  for (const r of ranges) {
    const sw = parseIpLiteral(r.start)!.ipv6Words!;
    const ew = parseIpLiteral(r.end)!.ipv6Words!;
    for (let i = 0; i < 4; i++) {
      view.setUint32(off + i * 4, sw[i]!, false);
      view.setUint32(off + 16 + i * 4, ew[i]!, false);
    }
    view.setUint32(off + 32, r.recIdx, false);
    off += 36;
  }
  out.set(dictBytes, off);
  return out;
}

describe("Pure-Cloudflare R2 GEOS v1 edge shard pipeline (zero VPS / zero Tunnel)", () => {
  it("resolves IPv4, CN ip2region, IPv6, batch, Web UI, and MCP purely from R2 shards", async () => {
    const freshEpoch = Math.floor(Date.now() / 1000) - 3600;

    // Build real GEOS v1 shards matching Go internal/edgeshard format
    const usShardGz = await gzipBytes(
      encodeGeosV4(
        [{ start: "8.8.8.0", end: "8.8.8.255", recIdx: 0 }],
        [[
          "US", "United States", "California", "California", "Mountain View", "", "US-CA",
          "America/Los_Angeles", 37.386, -122.0838, 1000, 15169, "Google LLC", "Google LLC",
          "maxmind_city", "GeoLite2-City", freshEpoch, 1,
        ]],
      ),
    );
    const cnShardGz = await gzipBytes(
      encodeGeosV4(
        [{ start: "114.114.114.0", end: "114.114.114.255", recIdx: 0 }],
        [[
          "CN", "China", "江苏省", "江苏省", "南京市", "南京市", "CN-JS",
          "Asia/Shanghai", 32.0603, 118.7969, 50, 4134, "Chinanet", "电信",
          "maxmind_city", "GeoLite2-City", freshEpoch, 0,
        ]],
      ),
    );
    const v6ShardGz = await gzipBytes(
      encodeGeosV6(
        [{ start: "2001:4860:4860::", end: "2001:4860:4860:ffff:ffff:ffff:ffff:ffff", recIdx: 0 }],
        [[
          "US", "United States", "California", "California", "Mountain View", "", "US-CA",
          "America/Los_Angeles", 37.386, -122.0838, 1000, 15169, "Google LLC", "Google LLC",
          "maxmind_city", "GeoLite2-City", freshEpoch, 1,
        ]],
      ),
    );

    const usBucket = computeV4BucketKey(parseIpLiteral("8.8.8.8")!.ipv4Int!, 10);
    const cnBucket = computeV4BucketKey(parseIpLiteral("114.114.114.114")!.ipv4Int!, 10);
    const v6Bucket = computeV6BucketKey(parseIpLiteral("2001:4860:4860::8888")!.ipv6Words!, 20);

    const usKey = "edge/v1/shards/test-us-v4.bin.gz";
    const cnKey = "edge/v1/shards/test-cn-v4.bin.gz";
    const v6Key = "edge/v1/shards/test-us-v6.bin.gz";

    const manifest: EdgeManifest = {
      schema_version: 1,
      revision: "20261231-test0001",
      generated_at: new Date().toISOString(),
      ipv4_prefix_bits: 10,
      ipv6_prefix_bits: 20,
      db_edition: "GeoLite2-City",
      db_epoch: freshEpoch,
      v4_shards: {
        [usBucket]: usKey,
        [cnBucket]: cnKey,
      },
      v6_shards: {
        [v6Bucket]: v6Key,
      },
    };

    await runtimeEnv.GEOIP_R2.put(usKey, usShardGz);
    await runtimeEnv.GEOIP_R2.put(cnKey, cnShardGz);
    await runtimeEnv.GEOIP_R2.put(v6Key, v6ShardGz);
    await runtimeEnv.GEOIP_R2.put("edge/v1/manifest.json", JSON.stringify(manifest));

    // 1. /healthz reports pure R2 backend with 0 origins configured
    const healthRes = await SELF.fetch("https://geoip.example.com/healthz");
    expect(healthRes.status).toBe(200);
    expect(await healthRes.json()).toMatchObject({
      status: "ok",
      backend: "r2",
      r2_bound: true,
      origins_configured: 0,
    });

    // 2. IPv4 US lookup from R2
    const usRes = await SELF.fetch("https://geoip.example.com/api/v1/ip/8.8.8.8", {
      headers: { "CF-Connecting-IP": "198.51.100.1" },
    });
    expect(usRes.status).toBe(200);
    const usRec = (await usRes.json()) as GeoRecord;
    expect(usRec).toMatchObject({
      ip: "8.8.8.8",
      country: "US",
      city: "Mountain View",
      asn: 15169,
      asn_org: "Google LLC",
      accuracy_radius: 1000,
      is_anycast: true,
      degraded: false,
      attribution: MAXMIND_ATTRIBUTION,
    });

    // 3. IPv4 CN lookup with ip2region Chinese province/city/ISP from R2
    const cnRes = await SELF.fetch("https://geoip.example.com/api/v1/ip/114.114.114.114", {
      headers: { "CF-Connecting-IP": "198.51.100.1" },
    });
    expect(cnRes.status).toBe(200);
    const cnRec = (await cnRes.json()) as GeoRecord;
    expect(cnRec).toMatchObject({
      ip: "114.114.114.114",
      country: "CN",
      region_name: "江苏省",
      city: "南京市",
      isp: "电信",
      asn: 4134,
    });

    // 4. IPv6 lookup + /64 edge caching + /128 ip restoration
    const v6Res1 = await SELF.fetch("https://geoip.example.com/api/v1/ip/2001:4860:4860::8888", {
      headers: { "CF-Connecting-IP": "198.51.100.1" },
    });
    expect(v6Res1.status).toBe(200);
    expect(((await v6Res1.json()) as GeoRecord).ip).toBe("2001:4860:4860::8888");

    const v6Res2 = await SELF.fetch("https://geoip.example.com/api/v1/ip/2001:4860:4860::8844", {
      headers: { "CF-Connecting-IP": "198.51.100.1" },
    });
    expect(v6Res2.status).toBe(200);
    expect(((await v6Res2.json()) as GeoRecord).ip).toBe("2001:4860:4860::8844");

    // 5. Missing IP in manifest -> clean 404
    const missRes = await SELF.fetch("https://geoip.example.com/api/v1/ip/9.9.9.9", {
      headers: { "CF-Connecting-IP": "198.51.100.1" },
    });
    expect(missRes.status).toBe(404);

    // 6. Batch lookup combining US + CN + IPv6 + RFC Private purely on R2
    const batchRes = await SELF.fetch("https://geoip.example.com/api/v1/batch", {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        "CF-Connecting-IP": "198.51.100.1",
      },
      body: JSON.stringify({
        ips: ["8.8.8.8", "114.114.114.114", "2001:4860:4860::8888", "10.0.0.1"],
      }),
    });
    expect(batchRes.status).toBe(200);
    const batch = (await batchRes.json()) as BatchLookupResponse;
    expect(batch.summary.resolved).toBe(4);
    expect(batch.summary.errors).toBe(0);
    expect(batch.summary.private_local).toBe(1);

    // 7. Web UI deep-link renders CN info, quick-try chips, API snippets, and MaxMind attribution
    const htmlRes = await SELF.fetch("https://geoip.example.com/?ip=114.114.114.114", {
      headers: {
        "CF-Connecting-IP": "198.51.100.1",
        Accept: "text/html",
      },
    });
    expect(htmlRes.status).toBe(200);
    const html = await htmlRes.text();
    expect(html).toContain("南京市");
    expect(html).toContain("电信");
    expect(html).toContain("Quick API &amp; Agent Usage");
    expect(html).toContain(MAXMIND_ATTRIBUTION);

    // 8. MCP lookup_ip works purely from R2
    const mcpRes = await SELF.fetch("https://geoip.example.com/mcp", {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        "CF-Connecting-IP": "198.51.100.1",
      },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: 42,
        method: "tools/call",
        params: { name: "lookup_ip", arguments: { ip: "114.114.114.114" } },
      }),
    });
    expect(mcpRes.status).toBe(200);
    const mcpBody = (await mcpRes.json()) as { result: { structuredContent: GeoRecord } };
    expect(mcpBody.result.structuredContent.city).toBe("南京市");
    expect(mcpBody.result.structuredContent.isp).toBe("电信");
  });
});
