import type { ALLOWED_PURPOSES } from "./constants.js";

export type IpVersion = 4 | 6;

export type IpScope =
  | "public"
  | "private"
  | "loopback"
  | "cgnat"
  | "link_local"
  | "multicast"
  | "unspecified"
  | "documentation"
  | "benchmarking"
  | "discard"
  | "broadcast"
  | "reserved";

export type GeoIPPurpose = (typeof ALLOWED_PURPOSES)[number];

export interface ParsedIp {
  version: IpVersion;
  canonical: string;
  isPrivate: boolean;
  scope: IpScope;
  /** Internal cache key identifier: IPv4 /32 or IPv6 /64 prefix. */
  cacheKey: string;
  /** Rate-limit bucket key identifier: IPv4 /32 or IPv6 /64 prefix. */
  rateLimitKey: string;
  /** Normalized /64 CIDR prefix for IPv6 addresses. */
  prefix64?: string;
  /** Unsigned 32-bit integer value for IPv4 addresses. */
  ipv4Int?: number;
  /** Four unsigned 32-bit big-endian words for IPv6 addresses. */
  ipv6Words?: readonly [number, number, number, number];
}

export interface GeoRecord {
  ip: string;
  country: string;
  country_name: string;
  region: string;
  region_name: string;
  city: string;
  city_name_zh: string;
  subdivision_code: string;
  timezone: string;
  latitude: number | null;
  longitude: number | null;
  /** Approximate geolocation radius in kilometers (paired with latitude/longitude). */
  accuracy_radius: number | null;
  asn: number | null;
  asn_org: string;
  isp: string;
  source: string;
  db_edition: string;
  db_epoch: number | null;
  db_stale: boolean;
  is_anycast: boolean;
  is_private: boolean;
  ip_scope: IpScope;
  degraded: boolean;
  attribution: string;
}

export type CacheStatus = "HIT" | "MISS" | "BYPASS";

export type LookupOutcome =
  | {
      ok: true;
      record: GeoRecord;
      cacheStatus: CacheStatus;
      degraded: boolean;
    }
  | {
      ok: false;
      code: "not_found" | "upstream_unavailable" | "db_stale";
      status: 404 | 503;
      message: string;
    };

export interface BatchItemOk {
  ip: string;
  status: "ok";
  cache: CacheStatus;
  record: GeoRecord;
}

export interface BatchItemError {
  ip: string;
  status: "not_found" | "upstream_unavailable" | "db_stale";
  error: {
    code: string;
    message: string;
  };
}

export type BatchItemResult = BatchItemOk | BatchItemError;

export interface BatchLookupResponse {
  results: BatchItemResult[];
  summary: {
    requested: number;
    unique: number;
    resolved: number;
    cache_hits: number;
    private_local: number;
    errors: number;
  };
  attribution: string;
}
