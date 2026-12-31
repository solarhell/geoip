import { readCachedRecord, writeCachedRecord } from "./cache.js";
import { evaluateDbFreshness, isStaleDbRejectMode, resolveCacheTtlSeconds } from "./compliance.js";
import { MAXMIND_ATTRIBUTION } from "./constants.js";
import { buildRfcSpecialRecord } from "./ip.js";
import type {
  BatchItemResult,
  BatchLookupResponse,
  GeoIPPurpose,
  GeoRecord,
  LookupOutcome,
  ParsedIp,
} from "./types.js";
import { buildCloudflareCfFallback, fetchGeoipUpstream } from "./upstream.js";

export interface LookupDeps {
  env: Env;
  ctx: ExecutionContext;
  cache: Cache;
  fetchFn?: typeof fetch;
  nowSec?: number;
}

export interface SingleLookupOptions {
  purpose: GeoIPPurpose;
  allowCfFallback: boolean;
  cf?: IncomingRequestCfProperties;
}

export async function lookupSingleIp(
  parsed: ParsedIp,
  options: SingleLookupOptions,
  deps: LookupDeps,
): Promise<LookupOutcome> {
  const nowSec = deps.nowSec ?? Math.floor(Date.now() / 1000);

  // 1. Local 0ms interception for all non-public / RFC-special IPs (never touches cache or origin).
  if (parsed.isPrivate) {
    return {
      ok: true,
      record: buildRfcSpecialRecord(parsed),
      cacheStatus: "BYPASS",
      degraded: false,
    };
  }

  // 2. Check Cloudflare edge cache (stores normalized GeoRecord JSON only; IPv6 keyed by /64).
  const cached = await readCachedRecord(deps.cache, parsed, nowSec);
  if (cached) {
    return {
      ok: true,
      record: cached,
      cacheStatus: "HIT",
      degraded: false,
    };
  }

  // 3. Query HA geoipd ConnectRPC upstreams.
  const upstream = await fetchGeoipUpstream(parsed, options.purpose, deps.env, deps.fetchFn);
  if (!upstream.ok) {
    if (upstream.code === "upstream_unavailable" && options.allowCfFallback) {
      return {
        ok: true,
        record: buildCloudflareCfFallback(parsed, options.cf),
        cacheStatus: "BYPASS",
        degraded: true,
      };
    }
    return {
      ok: false,
      code: upstream.code,
      status: upstream.code === "not_found" ? 404 : 503,
      message: upstream.message,
    };
  }

  // 4. MaxMind GeoLite2 30-day refresh guard (warn & skip cache, or reject if configured).
  const freshness = evaluateDbFreshness(upstream.record.db_epoch, nowSec);
  const record: GeoRecord = {
    ...upstream.record,
    ip: parsed.canonical,
    db_stale: freshness.stale,
    attribution: MAXMIND_ATTRIBUTION,
  };

  if (freshness.stale) {
    console.warn(
      JSON.stringify({
        event: "geoip_db_stale",
        db_edition: record.db_edition,
        db_epoch: record.db_epoch,
        age_days: freshness.ageSeconds !== null ? Math.floor(freshness.ageSeconds / 86_400) : null,
        mode: isStaleDbRejectMode(deps.env.STALE_DB_MODE) ? "reject" : "warn",
      }),
    );
    if (isStaleDbRejectMode(deps.env.STALE_DB_MODE)) {
      return {
        ok: false,
        code: "db_stale",
        status: 503,
        message: "GeoIP database exceeded maximum freshness window (29 days)",
      };
    }
  } else {
    const ttl = resolveCacheTtlSeconds(deps.env.CACHE_TTL_SECONDS);
    deps.ctx.waitUntil(writeCachedRecord(deps.cache, parsed, record, ttl));
  }

  return {
    ok: true,
    record,
    cacheStatus: "MISS",
    degraded: false,
  };
}

/**
 * Deduplicates canonical IPs, intercepts non-public IPs locally in 0ms, checks edge
 * cache per unique cache key (coalescing same IPv6 /64 prefix), fans out cache misses
 * concurrently via Promise.all over HTTP/2, and restores each requested IP's canonical form.
 */
export async function lookupBatchIps(
  parsedList: readonly ParsedIp[],
  purpose: GeoIPPurpose,
  deps: LookupDeps,
): Promise<{ response: BatchLookupResponse; allPublicUpstreamsFailed: boolean }> {
  const nowSec = deps.nowSec ?? Math.floor(Date.now() / 1000);
  const ttl = resolveCacheTtlSeconds(deps.env.CACHE_TTL_SECONDS);
  const rejectStale = isStaleDbRejectMode(deps.env.STALE_DB_MODE);

  // Deduplicate by canonical IP while preserving first-seen order.
  const uniqueIps: ParsedIp[] = [];
  const seenCanonical = new Set<string>();
  for (const item of parsedList) {
    if (!seenCanonical.has(item.canonical)) {
      seenCanonical.add(item.canonical);
      uniqueIps.push(item);
    }
  }

  // Coalesce public IPs sharing the same cacheKey (e.g. multiple IPv6 addresses in one /64).
  const representativeByCacheKey = new Map<string, ParsedIp>();
  for (const item of uniqueIps) {
    if (!item.isPrivate && !representativeByCacheKey.has(item.cacheKey)) {
      representativeByCacheKey.set(item.cacheKey, item);
    }
  }

  const cacheKeys = Array.from(representativeByCacheKey.values());
  const cacheHits = new Map<string, GeoRecord>();
  const cacheMisses: ParsedIp[] = [];

  await Promise.all(
    cacheKeys.map(async (rep) => {
      const hit = await readCachedRecord(deps.cache, rep, nowSec);
      if (hit) {
        cacheHits.set(rep.cacheKey, hit);
      } else {
        cacheMisses.push(rep);
      }
    }),
  );

  // Fan out cache misses concurrently to geoipd Lookup over HTTP/2.
  const upstreamByCacheKey = new Map<string, LookupOutcome>();
  await Promise.all(
    cacheMisses.map(async (rep) => {
      const res = await fetchGeoipUpstream(rep, purpose, deps.env, deps.fetchFn);
      if (!res.ok) {
        upstreamByCacheKey.set(rep.cacheKey, {
          ok: false,
          code: res.code,
          status: res.code === "not_found" ? 404 : 503,
          message: res.message,
        });
        return;
      }

      const freshness = evaluateDbFreshness(res.record.db_epoch, nowSec);
      const record: GeoRecord = {
        ...res.record,
        db_stale: freshness.stale,
        attribution: MAXMIND_ATTRIBUTION,
      };
      if (freshness.stale) {
        console.warn(
          JSON.stringify({
            event: "geoip_db_stale",
            db_edition: record.db_edition,
            db_epoch: record.db_epoch,
            age_days: freshness.ageSeconds !== null ? Math.floor(freshness.ageSeconds / 86_400) : null,
            mode: rejectStale ? "reject" : "warn",
          }),
        );
        if (rejectStale) {
          upstreamByCacheKey.set(rep.cacheKey, {
            ok: false,
            code: "db_stale",
            status: 503,
            message: "GeoIP database exceeded maximum freshness window (29 days)",
          });
          return;
        }
      } else {
        deps.ctx.waitUntil(writeCachedRecord(deps.cache, rep, record, ttl));
      }

      upstreamByCacheKey.set(rep.cacheKey, {
        ok: true,
        record,
        cacheStatus: "MISS",
        degraded: false,
      });
    }),
  );

  let resolved = 0;
  let cacheHitCount = 0;
  let privateLocal = 0;
  let errors = 0;
  let publicCount = 0;
  let upstreamUnavailableCount = 0;

  const results: BatchItemResult[] = uniqueIps.map((item) => {
    if (item.isPrivate) {
      resolved++;
      privateLocal++;
      return {
        ip: item.canonical,
        status: "ok",
        cache: "BYPASS",
        record: buildRfcSpecialRecord(item),
      };
    }

    publicCount++;
    const hit = cacheHits.get(item.cacheKey);
    if (hit) {
      resolved++;
      cacheHitCount++;
      return {
        ip: item.canonical,
        status: "ok",
        cache: "HIT",
        record: { ...hit, ip: item.canonical },
      };
    }

    const fetched = upstreamByCacheKey.get(item.cacheKey);
    if (fetched && fetched.ok) {
      resolved++;
      return {
        ip: item.canonical,
        status: "ok",
        cache: "MISS",
        record: { ...fetched.record, ip: item.canonical },
      };
    }

    errors++;
    const code = fetched && !fetched.ok ? fetched.code : "upstream_unavailable";
    if (code === "upstream_unavailable" || code === "db_stale") {
      upstreamUnavailableCount++;
    }
    return {
      ip: item.canonical,
      status: code,
      error: {
        code,
        message: fetched && !fetched.ok ? fetched.message : "Upstream geoipd service unavailable",
      },
    };
  });

  const allPublicUpstreamsFailed =
    publicCount > 0 && resolved === 0 && upstreamUnavailableCount === publicCount;

  return {
    response: {
      results,
      summary: {
        requested: parsedList.length,
        unique: uniqueIps.length,
        resolved,
        cache_hits: cacheHitCount,
        private_local: privateLocal,
        errors,
      },
      attribution: MAXMIND_ATTRIBUTION,
    },
    allPublicUpstreamsFailed,
  };
}
