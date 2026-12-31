import { resolveCacheTtlSeconds } from "./compliance.js";
import { CACHE_ORIGIN, MAX_CACHE_TTL_SECONDS, MAXMIND_ATTRIBUTION } from "./constants.js";
import type { GeoRecord, ParsedIp } from "./types.js";

const GEOS_MAGIC = 0x47454f53; // "GEOS"
const GEOS_VERSION = 1;
const GEOS_HEADER_SIZE = 16;
const MANIFEST_CACHE_TTL_SECONDS = 300;
const DEFAULT_EDGE_PREFIX = "edge/v1";

export interface EdgeManifest {
  schema_version: number;
  revision: string;
  generated_at: string;
  ipv4_prefix_bits: number;
  ipv6_prefix_bits: number;
  db_edition: string;
  db_epoch: number;
  v4_shards: Record<string, string>;
  v6_shards: Record<string, string>;
}

export type R2LookupResult =
  | { status: "found"; record: GeoRecord }
  | { status: "not_found" }
  | { status: "unavailable"; reason: string };

type ShardTuple = [
  country: string,
  country_name: string,
  region: string,
  region_name: string,
  city: string,
  city_name_zh: string,
  subdivision_code: string,
  timezone: string,
  latitude: number | null,
  longitude: number | null,
  accuracy_radius: number | null,
  asn: number | null,
  asn_org: string,
  isp: string,
  source: string,
  db_edition: string,
  db_epoch: number | null,
  is_anycast: number,
];

function normalizeEdgePrefix(raw: string | undefined): string {
  const trimmed = (raw ?? "").trim().replace(/^\/+|\/+$/g, "");
  return trimmed || DEFAULT_EDGE_PREFIX;
}

function hexWidth(bits: number): number {
  return Math.ceil(bits / 4);
}

export function computeV4BucketKey(ipv4Int: number, prefixBits: number): string {
  const shift = 32 - prefixBits;
  const bucket = shift >= 32 ? 0 : (ipv4Int >>> shift);
  return bucket.toString(16).padStart(hexWidth(prefixBits), "0");
}

export function computeV6BucketKey(
  words: readonly [number, number, number, number],
  prefixBits: number,
): string {
  // prefixBits is <= 32 (default 20), so the bucket lives entirely within words[0].
  const shift = 32 - prefixBits;
  const bucket = shift >= 32 ? 0 : (words[0] >>> shift);
  return bucket.toString(16).padStart(hexWidth(prefixBits), "0");
}

async function decompressGzip(compressed: ArrayBuffer): Promise<Uint8Array> {
  const stream = new Blob([compressed]).stream().pipeThrough(new DecompressionStream("gzip"));
  const buf = await new Response(stream).arrayBuffer();
  return new Uint8Array(buf);
}

function compareV6At(view: DataView, byteOffset: number, target: readonly [number, number, number, number]): number {
  for (let i = 0; i < 4; i++) {
    const a = view.getUint32(byteOffset + i * 4, false);
    const b = target[i]!;
    if (a < b) return -1;
    if (a > b) return 1;
  }
  return 0;
}

/**
 * Decodes a decompressed GEOS v1 binary shard and binary-searches for parsed IP.
 * Only parses the compact JSON dictionary slice once a matching range is found.
 */
export function searchGeosShardBytes(raw: Uint8Array, parsed: ParsedIp): GeoRecord | null {
  if (raw.byteLength < GEOS_HEADER_SIZE) {
    throw new Error("GEOS shard truncated header");
  }
  const view = new DataView(raw.buffer, raw.byteOffset, raw.byteLength);
  if (view.getUint32(0, false) !== GEOS_MAGIC) {
    throw new Error("GEOS shard invalid magic");
  }
  if (view.getUint8(4) !== GEOS_VERSION) {
    throw new Error(`GEOS shard unsupported version ${view.getUint8(4)}`);
  }
  const addrBytes = view.getUint8(5);
  const expectedAddrBytes = parsed.version === 4 ? 4 : 16;
  if (addrBytes !== expectedAddrBytes) {
    throw new Error(`GEOS shard address width mismatch: got ${addrBytes}, want ${expectedAddrBytes}`);
  }

  const rangeCount = view.getUint32(8, false);
  const dictLen = view.getUint32(12, false);
  const entrySize = addrBytes * 2 + 4;
  const tableEnd = GEOS_HEADER_SIZE + rangeCount * entrySize;
  if (tableEnd + dictLen !== raw.byteLength) {
    throw new Error("GEOS shard length mismatch");
  }

  let matchedRecIdx = -1;
  let lo = 0;
  let hi = rangeCount - 1;

  if (parsed.version === 4) {
    const target = parsed.ipv4Int!;
    while (lo <= hi) {
      const mid = (lo + hi) >>> 1;
      const off = GEOS_HEADER_SIZE + mid * 12;
      const start = view.getUint32(off, false);
      if (target < start) {
        hi = mid - 1;
        continue;
      }
      const end = view.getUint32(off + 4, false);
      if (target > end) {
        lo = mid + 1;
        continue;
      }
      matchedRecIdx = view.getUint32(off + 8, false);
      break;
    }
  } else {
    const target = parsed.ipv6Words!;
    while (lo <= hi) {
      const mid = (lo + hi) >>> 1;
      const off = GEOS_HEADER_SIZE + mid * 36;
      // Compare range start vs target
      const cmpStart = compareV6At(view, off, target);
      if (cmpStart > 0) {
        hi = mid - 1;
        continue;
      }
      const cmpEnd = compareV6At(view, off + 16, target);
      if (cmpEnd < 0) {
        lo = mid + 1;
        continue;
      }
      matchedRecIdx = view.getUint32(off + 32, false);
      break;
    }
  }

  if (matchedRecIdx < 0) {
    return null;
  }

  const dictSlice = raw.subarray(tableEnd, tableEnd + dictLen);
  const dict = JSON.parse(new TextDecoder().decode(dictSlice)) as ShardTuple[];
  const tuple = dict[matchedRecIdx];
  if (!tuple || !Array.isArray(tuple) || tuple.length < 18) {
    throw new Error(`GEOS shard missing dictionary entry ${matchedRecIdx}`);
  }

  return {
    ip: parsed.canonical,
    country: tuple[0] || "",
    country_name: tuple[1] || "",
    region: tuple[2] || "",
    region_name: tuple[3] || "",
    city: tuple[4] || "",
    city_name_zh: tuple[5] || "",
    subdivision_code: tuple[6] || "",
    timezone: tuple[7] || "",
    latitude: typeof tuple[8] === "number" ? tuple[8] : null,
    longitude: typeof tuple[9] === "number" ? tuple[9] : null,
    accuracy_radius: typeof tuple[10] === "number" ? tuple[10] : null,
    asn: typeof tuple[11] === "number" ? tuple[11] : null,
    asn_org: tuple[12] || "",
    isp: tuple[13] || "",
    source: tuple[14] || "maxmind_city",
    db_edition: tuple[15] || "",
    db_epoch: typeof tuple[16] === "number" ? tuple[16] : null,
    db_stale: false,
    is_anycast: Boolean(tuple[17]),
    is_private: false,
    ip_scope: "public",
    degraded: false,
    attribution: MAXMIND_ATTRIBUTION,
  };
}

/**
 * Per-request memoized R2 shard reader so batch lookups hitting the same /10 or
 * /20 shard read and decompress that shard at most once.
 */
export class R2ShardReader {
  private manifestPromise: Promise<EdgeManifest | null> | null = null;
  private shardPromises = new Map<string, Promise<Uint8Array | null>>();

  constructor(
    private readonly env: Env,
    private readonly cache: Cache,
    private readonly ctx: ExecutionContext,
  ) {}

  private async getManifest(): Promise<EdgeManifest | null> {
    if (!this.env.GEOIP_R2) {
      return null;
    }
    if (!this.manifestPromise) {
      this.manifestPromise = this.loadManifest();
    }
    return this.manifestPromise;
  }

  private async loadManifest(): Promise<EdgeManifest | null> {
    const prefix = normalizeEdgePrefix(this.env.EDGE_MANIFEST_PREFIX);
    const manifestKey = `${prefix}/manifest.json`;
    const cacheReq = new Request(`${CACHE_ORIGIN}/edge/manifest/${encodeURIComponent(manifestKey)}`, {
      method: "GET",
    });

    const cached = await this.cache.match(cacheReq);
    if (cached) {
      try {
        const parsed = (await cached.json()) as EdgeManifest;
        if (parsed && parsed.schema_version === GEOS_VERSION && parsed.v4_shards && parsed.v6_shards) {
          return parsed;
        }
      } catch {
        // Fall through to R2 on corrupt cache entry.
      }
    }

    const obj = await this.env.GEOIP_R2.get(manifestKey);
    if (!obj) {
      return null;
    }
    const text = await obj.text();
    const parsed = JSON.parse(text) as EdgeManifest;
    if (!parsed || parsed.schema_version !== GEOS_VERSION || !parsed.v4_shards || !parsed.v6_shards) {
      throw new Error("Invalid edge manifest schema in R2");
    }

    this.ctx.waitUntil(
      this.cache.put(
        cacheReq,
        new Response(text, {
          status: 200,
          headers: {
            "Content-Type": "application/json; charset=utf-8",
            "Cache-Control": `public, max-age=${MANIFEST_CACHE_TTL_SECONDS}`,
          },
        }),
      ),
    );
    return parsed;
  }

  private async getShardBytes(shardKey: string): Promise<Uint8Array | null> {
    const existing = this.shardPromises.get(shardKey);
    if (existing) {
      return existing;
    }
    const p = this.loadShardBytes(shardKey);
    this.shardPromises.set(shardKey, p);
    return p;
  }

  private async loadShardBytes(shardKey: string): Promise<Uint8Array | null> {
    const cacheReq = new Request(`${CACHE_ORIGIN}/edge/shard/${encodeURIComponent(shardKey)}`, {
      method: "GET",
    });
    const cached = await this.cache.match(cacheReq);
    if (cached) {
      const buf = await cached.arrayBuffer();
      return decompressGzip(buf);
    }

    const obj = await this.env.GEOIP_R2.get(shardKey);
    if (!obj) {
      return null;
    }
    const gzBuf = await obj.arrayBuffer();
    const ttl = Math.min(MAX_CACHE_TTL_SECONDS, resolveCacheTtlSeconds(this.env.CACHE_TTL_SECONDS));
    this.ctx.waitUntil(
      this.cache.put(
        cacheReq,
        new Response(gzBuf.slice(0), {
          status: 200,
          headers: {
            "Content-Type": "application/octet-stream",
            "Cache-Control": `public, max-age=${ttl}`,
          },
        }),
      ),
    );
    return decompressGzip(gzBuf);
  }

  async lookup(parsed: ParsedIp): Promise<R2LookupResult> {
    try {
      const manifest = await this.getManifest();
      if (!manifest) {
        return { status: "unavailable", reason: "No edge manifest found in R2" };
      }

      const shardKey =
        parsed.version === 4
          ? manifest.v4_shards[computeV4BucketKey(parsed.ipv4Int!, manifest.ipv4_prefix_bits || 10)]
          : manifest.v6_shards[computeV6BucketKey(parsed.ipv6Words!, manifest.ipv6_prefix_bits || 20)];

      if (!shardKey) {
        return { status: "not_found" };
      }

      const raw = await this.getShardBytes(shardKey);
      if (!raw) {
        return { status: "unavailable", reason: `Referenced shard ${shardKey} missing from R2` };
      }

      const record = searchGeosShardBytes(raw, parsed);
      if (!record) {
        return { status: "not_found" };
      }
      if (record.db_epoch === null && manifest.db_epoch > 0) {
        record.db_epoch = manifest.db_epoch;
      }
      if (!record.db_edition && manifest.db_edition) {
        record.db_edition = manifest.db_edition;
      }
      return { status: "found", record };
    } catch (error) {
      const reason = error instanceof Error ? error.message : String(error);
      console.error(
        JSON.stringify({
          event: "geoip_r2_shard_error",
          error: reason,
        }),
      );
      return { status: "unavailable", reason };
    }
  }
}
