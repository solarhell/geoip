import { resolveCallerLabel, resolveUpstreamTimeoutMs } from "./compliance.js";
import { MAXMIND_ATTRIBUTION } from "./constants.js";
import type { GeoIPPurpose, GeoRecord, ParsedIp } from "./types.js";

const CONNECT_LOOKUP_PATH = "/geoip.v1.GeoIPService/Lookup";

export type UpstreamResult =
  | { ok: true; record: GeoRecord; origin: string }
  | { ok: false; code: "not_found" | "upstream_unavailable"; message: string };

interface WireGeoRecord {
  ip?: string;
  country?: string;
  countryName?: string;
  country_name?: string;
  region?: string;
  regionName?: string;
  region_name?: string;
  city?: string;
  cityNameZh?: string;
  city_name_zh?: string;
  subdivisionCode?: string;
  subdivision_code?: string;
  timezone?: string;
  latitude?: number | string;
  longitude?: number | string;
  accuracyRadius?: number | string;
  accuracy_radius?: number | string;
  asn?: number | string;
  asnOrg?: string;
  asn_org?: string;
  isp?: string;
  source?: string;
  dbEdition?: string;
  db_edition?: string;
  dbEpoch?: number | string;
  db_epoch?: number | string;
  isAnycast?: boolean;
  is_anycast?: boolean;
  isPrivate?: boolean;
  is_private?: boolean;
  ipScope?: string;
  ip_scope?: string;
}

interface WireLookupResponse {
  resolved?: WireGeoRecord;
  code?: string;
  message?: string;
}

function parseFlexInt(val: number | string | undefined): number | null {
  if (typeof val === "number") {
    return Number.isFinite(val) && val !== 0 ? Math.trunc(val) : null;
  }
  if (typeof val === "string") {
    const trimmed = val.trim();
    if (!trimmed) {
      return null;
    }
    const n = Number.parseInt(trimmed, 10);
    return Number.isFinite(n) && n !== 0 ? n : null;
  }
  return null;
}

function parseFlexFloat(val: number | string | undefined): number | null {
  if (typeof val === "number") {
    return Number.isFinite(val) ? val : null;
  }
  if (typeof val === "string") {
    const trimmed = val.trim();
    if (!trimmed) {
      return null;
    }
    const n = Number.parseFloat(trimmed);
    return Number.isFinite(n) ? n : null;
  }
  return null;
}

function firstNonEmpty(...values: Array<string | undefined>): string {
  for (const v of values) {
    if (typeof v === "string") {
      const s = v.trim();
      if (s.length > 0) {
        return s;
      }
    }
  }
  return "";
}

function normalizeOriginUrl(raw: string | undefined): string | null {
  if (!raw) {
    return null;
  }
  const trimmed = raw.trim().replace(/\/+$/, "");
  if (!trimmed) {
    return null;
  }
  try {
    const u = new URL(trimmed);
    if (u.protocol !== "https:" && u.protocol !== "http:") {
      return null;
    }
    if (u.username || u.password || u.search || u.hash) {
      return null;
    }
    return `${u.origin}${u.pathname.replace(/\/+$/, "")}`;
  } catch {
    return null;
  }
}

export function getConfiguredOrigins(env: Env): string[] {
  const origins: string[] = [];
  const primary = normalizeOriginUrl(env.GEOIP_ORIGIN_PRIMARY);
  const secondary = normalizeOriginUrl(env.GEOIP_ORIGIN_SECONDARY);
  if (primary) {
    origins.push(primary);
  }
  if (secondary && secondary !== primary) {
    origins.push(secondary);
  }
  return origins;
}

function normalizeWireRecord(canonicalIp: string, wire: WireGeoRecord): GeoRecord {
  const rawLat = parseFlexFloat(wire.latitude);
  const rawLon = parseFlexFloat(wire.longitude);
  const accuracyRadius = parseFlexInt(wire.accuracyRadius ?? wire.accuracy_radius);
  // Proto3 omits unset floats as 0; treat (0, 0) without accuracy_radius as absent coordinates.
  const hasCoords =
    rawLat !== null &&
    rawLon !== null &&
    !(rawLat === 0 && rawLon === 0 && accuracyRadius === null);

  return {
    ip: canonicalIp,
    country: firstNonEmpty(wire.country).toUpperCase(),
    country_name: firstNonEmpty(wire.countryName, wire.country_name),
    region: firstNonEmpty(wire.region),
    region_name: firstNonEmpty(wire.regionName, wire.region_name, wire.region),
    city: firstNonEmpty(wire.city),
    city_name_zh: firstNonEmpty(wire.cityNameZh, wire.city_name_zh),
    subdivision_code: firstNonEmpty(wire.subdivisionCode, wire.subdivision_code),
    timezone: firstNonEmpty(wire.timezone),
    latitude: hasCoords ? rawLat : null,
    longitude: hasCoords ? rawLon : null,
    accuracy_radius: hasCoords ? accuracyRadius : null,
    asn: parseFlexInt(wire.asn),
    asn_org: firstNonEmpty(wire.asnOrg, wire.asn_org),
    isp: firstNonEmpty(wire.isp, wire.asnOrg, wire.asn_org),
    source: firstNonEmpty(wire.source) || "maxmind_city",
    db_edition: firstNonEmpty(wire.dbEdition, wire.db_edition),
    db_epoch: parseFlexInt(wire.dbEpoch ?? wire.db_epoch),
    db_stale: false,
    is_anycast: Boolean(wire.isAnycast ?? wire.is_anycast),
    is_private: Boolean(wire.isPrivate ?? wire.is_private),
    ip_scope: (firstNonEmpty(wire.ipScope, wire.ip_scope) as GeoRecord["ip_scope"]) || "public",
    degraded: false,
    attribution: MAXMIND_ATTRIBUTION,
  };
}

/**
 * Calls primary and (on transport/5xx/Access-redirect failure) secondary geoipd
 * ConnectRPC origins with Cloudflare Access Service Token and observability headers.
 */
export async function fetchGeoipUpstream(
  parsed: ParsedIp,
  purpose: GeoIPPurpose,
  env: Env,
  fetchFn: typeof fetch = fetch,
): Promise<UpstreamResult> {
  const origins = getConfiguredOrigins(env);
  if (origins.length === 0) {
    return {
      ok: false,
      code: "upstream_unavailable",
      message: "No geoipd upstream origins configured",
    };
  }

  const caller = resolveCallerLabel(env.GEOIP_CALLER);
  const timeoutMs = resolveUpstreamTimeoutMs(env.UPSTREAM_TIMEOUT_MS);
  const headers = new Headers({
    "Content-Type": "application/json",
    Accept: "application/json",
    "Connect-Protocol-Version": "1",
    "X-GeoIP-Caller": caller,
    "X-GeoIP-Purpose": purpose,
  });

  const optionalSecrets = env as unknown as Record<string, string | undefined>;
  const accessId = optionalSecrets.CF_ACCESS_CLIENT_ID?.trim();
  const accessSecret = optionalSecrets.CF_ACCESS_CLIENT_SECRET?.trim();
  if (accessId && accessSecret) {
    headers.set("CF-Access-Client-Id", accessId);
    headers.set("CF-Access-Client-Secret", accessSecret);
  }
  const bearerToken = optionalSecrets.GEOIP_ORIGIN_TOKEN?.trim();
  if (bearerToken) {
    headers.set("Authorization", `Bearer ${bearerToken}`);
  }

  const body = JSON.stringify({ ip: parsed.canonical });
  let lastFailure = "Upstream geoipd service unavailable";

  for (let i = 0; i < origins.length; i++) {
    const origin = origins[i]!;
    const url = `${origin}${CONNECT_LOOKUP_PATH}`;
    try {
      const response = await fetchFn(url, {
        method: "POST",
        headers,
        body,
        redirect: "manual",
        signal: AbortSignal.timeout(timeoutMs),
      });

      if (response.status === 404) {
        return {
          ok: false,
          code: "not_found",
          message: `No geo record found for ${parsed.canonical}`,
        };
      }

      if (response.status < 200 || response.status >= 300) {
        lastFailure = `Upstream origin returned HTTP ${response.status}`;
        console.error(
          JSON.stringify({
            event: "geoip_upstream_http_error",
            origin_index: i,
            status: response.status,
            purpose,
          }),
        );
        continue;
      }

      const payload = (await response.json()) as WireLookupResponse | null;
      if (!payload || typeof payload !== "object") {
        lastFailure = "Upstream origin returned invalid JSON payload";
        continue;
      }
      if (payload.code === "not_found" || !payload.resolved) {
        return {
          ok: false,
          code: "not_found",
          message: `No geo record found for ${parsed.canonical}`,
        };
      }

      return {
        ok: true,
        record: normalizeWireRecord(parsed.canonical, payload.resolved),
        origin,
      };
    } catch (error) {
      lastFailure = error instanceof Error ? error.message : String(error);
      console.error(
        JSON.stringify({
          event: "geoip_upstream_fetch_error",
          origin_index: i,
          error: lastFailure,
          purpose,
        }),
      );
    }
  }

  return {
    ok: false,
    code: "upstream_unavailable",
    message: lastFailure,
  };
}

/**
 * Builds a degraded fallback GeoRecord from Cloudflare's request.cf metadata.
 * Used exclusively when all geoipd origins are unreachable AND the caller is
 * querying their own IP (GET / without ?ip= or GET /api/v1/ip).
 */
export function buildCloudflareCfFallback(
  parsed: ParsedIp,
  cf: IncomingRequestCfProperties | undefined,
): GeoRecord {
  const country = typeof cf?.country === "string" ? cf.country.trim().toUpperCase() : "";
  const region = typeof cf?.region === "string" ? cf.region.trim() : "";
  const regionCode = typeof cf?.regionCode === "string" ? cf.regionCode.trim().toUpperCase() : "";
  const city = typeof cf?.city === "string" ? cf.city.trim() : "";
  const timezone = typeof cf?.timezone === "string" ? cf.timezone.trim() : "";
  const lat = parseFlexFloat(cf?.latitude);
  const lon = parseFlexFloat(cf?.longitude);
  const hasCoords = lat !== null && lon !== null;
  const asn = typeof cf?.asn === "number" && Number.isFinite(cf.asn) && cf.asn > 0 ? Math.trunc(cf.asn) : null;
  const asnOrg = typeof cf?.asOrganization === "string" ? cf.asOrganization.trim() : "";
  const subdivisionCode = country && regionCode ? `${country}-${regionCode}` : "";

  return {
    ip: parsed.canonical,
    country,
    country_name: "",
    region,
    region_name: region,
    city,
    city_name_zh: "",
    subdivision_code: subdivisionCode,
    timezone,
    latitude: hasCoords ? lat : null,
    longitude: hasCoords ? lon : null,
    accuracy_radius: null,
    asn,
    asn_org: asnOrg,
    isp: asnOrg,
    source: "cloudflare_cf",
    db_edition: "cloudflare-edge-cf",
    db_epoch: null,
    db_stale: false,
    is_anycast: false,
    is_private: false,
    ip_scope: "public",
    degraded: true,
    attribution: MAXMIND_ATTRIBUTION,
  };
}
