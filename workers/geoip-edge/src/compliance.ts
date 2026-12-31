import {
  DEFAULT_CACHE_TTL_SECONDS,
  DEFAULT_CALLER_LABEL,
  DEFAULT_UPSTREAM_TIMEOUT_MS,
  MAX_CACHE_TTL_SECONDS,
  MAX_UPSTREAM_TIMEOUT_MS,
  MIN_CACHE_TTL_SECONDS,
  MIN_UPSTREAM_TIMEOUT_MS,
  STALE_DB_AGE_SECONDS,
} from "./constants.js";

const LABEL_RE = /^[a-z0-9_-]{1,32}$/;

export interface DbFreshness {
  stale: boolean;
  ageSeconds: number | null;
}

/**
 * Checks MaxMind GeoLite2 30-day refresh compliance against a 29-day guard window.
 */
export function evaluateDbFreshness(dbEpoch: number | null, nowSec = Math.floor(Date.now() / 1000)): DbFreshness {
  if (dbEpoch === null || !Number.isFinite(dbEpoch) || dbEpoch <= 0) {
    return { stale: false, ageSeconds: null };
  }
  const ageSeconds = nowSec - dbEpoch;
  return {
    stale: ageSeconds > STALE_DB_AGE_SECONDS,
    ageSeconds,
  };
}

/**
 * Resolves edge cache TTL strictly bounded to [60s, 86400s] (<= 24h per MaxMind EULA).
 */
export function resolveCacheTtlSeconds(rawValue: string | undefined): number {
  const parsed = Number.parseInt(rawValue ?? "", 10);
  if (!Number.isFinite(parsed) || parsed <= 0) {
    return DEFAULT_CACHE_TTL_SECONDS;
  }
  return Math.min(MAX_CACHE_TTL_SECONDS, Math.max(MIN_CACHE_TTL_SECONDS, parsed));
}

export function resolveUpstreamTimeoutMs(rawValue: string | undefined): number {
  const parsed = Number.parseInt(rawValue ?? "", 10);
  if (!Number.isFinite(parsed) || parsed <= 0) {
    return DEFAULT_UPSTREAM_TIMEOUT_MS;
  }
  return Math.min(MAX_UPSTREAM_TIMEOUT_MS, Math.max(MIN_UPSTREAM_TIMEOUT_MS, parsed));
}

export function resolveCallerLabel(rawValue: string | undefined): string {
  const candidate = (rawValue ?? "").trim().toLowerCase();
  if (LABEL_RE.test(candidate)) {
    return candidate;
  }
  return DEFAULT_CALLER_LABEL;
}

export function isStaleDbRejectMode(rawValue: string | undefined): boolean {
  return (rawValue ?? "").trim().toLowerCase() === "reject";
}
