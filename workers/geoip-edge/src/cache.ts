import { evaluateDbFreshness } from "./compliance.js";
import { CACHE_ORIGIN, MAX_CACHE_TTL_SECONDS, MAXMIND_ATTRIBUTION } from "./constants.js";
import type { GeoRecord, ParsedIp } from "./types.js";

/**
 * Builds the internal cache URL for normalized GeoRecord JSON storage.
 * Public IPv4 keys by /32; public IPv6 keys by /64 prefix.
 */
export function buildInternalCacheUrl(parsed: ParsedIp): string {
  return `${CACHE_ORIGIN}/v1/ip/${encodeURIComponent(parsed.cacheKey)}`;
}

/**
 * Reads a normalized GeoRecord from edge cache and restores the caller's exact
 * canonical IP (crucial when an IPv6 /64 prefix cache entry serves a /128 query).
 * Re-validates db_epoch freshness on read so stale DB records are never served
 * past the 29-day compliance guard.
 */
export async function readCachedRecord(
  cache: Cache,
  parsed: ParsedIp,
  nowSec = Math.floor(Date.now() / 1000),
): Promise<GeoRecord | null> {
  if (parsed.isPrivate) {
    return null;
  }
  const req = new Request(buildInternalCacheUrl(parsed), { method: "GET" });
  const hit = await cache.match(req);
  if (!hit) {
    return null;
  }
  try {
    const raw = (await hit.json()) as Partial<GeoRecord> | null;
    if (!raw || typeof raw !== "object" || typeof raw.source !== "string") {
      return null;
    }
    const dbEpoch = typeof raw.db_epoch === "number" && Number.isFinite(raw.db_epoch) ? raw.db_epoch : null;
    if (evaluateDbFreshness(dbEpoch, nowSec).stale) {
      return null;
    }
    return {
      ip: parsed.canonical,
      country: raw.country ?? "",
      country_name: raw.country_name ?? "",
      region: raw.region ?? "",
      region_name: raw.region_name ?? "",
      city: raw.city ?? "",
      city_name_zh: raw.city_name_zh ?? "",
      subdivision_code: raw.subdivision_code ?? "",
      timezone: raw.timezone ?? "",
      latitude: typeof raw.latitude === "number" ? raw.latitude : null,
      longitude: typeof raw.longitude === "number" ? raw.longitude : null,
      accuracy_radius: typeof raw.accuracy_radius === "number" ? raw.accuracy_radius : null,
      asn: typeof raw.asn === "number" ? raw.asn : null,
      asn_org: raw.asn_org ?? "",
      isp: raw.isp ?? "",
      source: raw.source,
      db_edition: raw.db_edition ?? "",
      db_epoch: dbEpoch,
      db_stale: false,
      is_anycast: Boolean(raw.is_anycast),
      is_private: false,
      ip_scope: "public",
      degraded: false,
      attribution: MAXMIND_ATTRIBUTION,
    };
  } catch {
    return null;
  }
}

/**
 * Persists only the internal normalized JSON GeoRecord into caches.default.
 * Never caches negotiated HTML/Text responses, non-public IPs, degraded records,
 * or records whose db_epoch exceeds the 29-day compliance window.
 */
export async function writeCachedRecord(
  cache: Cache,
  parsed: ParsedIp,
  record: GeoRecord,
  ttlSeconds: number,
): Promise<void> {
  if (parsed.isPrivate || record.is_private || record.degraded || record.db_stale) {
    return;
  }
  const safeTtl = Math.min(MAX_CACHE_TTL_SECONDS, Math.max(0, Math.floor(ttlSeconds)));
  if (safeTtl <= 0) {
    return;
  }

  // Store the normalized cache key in the cached JSON so no individual IPv6 /128
  // host identifier is persisted inside a shared /64 cache entry.
  const payload: GeoRecord = {
    ...record,
    ip: parsed.cacheKey,
    attribution: MAXMIND_ATTRIBUTION,
  };

  const req = new Request(buildInternalCacheUrl(parsed), { method: "GET" });
  const res = new Response(JSON.stringify(payload), {
    status: 200,
    headers: {
      "Content-Type": "application/json; charset=utf-8",
      "Cache-Control": `public, max-age=${safeTtl}`,
    },
  });
  await cache.put(req, res);
}
