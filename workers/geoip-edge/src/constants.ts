export const MAXMIND_ATTRIBUTION =
  "This product includes GeoLite2 Data created by MaxMind, available from https://www.maxmind.com.";

export const COARSE_LOCATION_NOTICE =
  "Coordinates are approximate (see accuracy_radius in km); IP geolocation cannot identify a specific street address or individual.";

export const MAX_CACHE_TTL_SECONDS = 86_400; // 24h strict cap for MaxMind GeoLite2 EULA compliance
export const MIN_CACHE_TTL_SECONDS = 60;
export const DEFAULT_CACHE_TTL_SECONDS = 21_600; // 6h default

// MaxMind GeoLite2 EULA requires replacing/deleting databases within 30 days of a newer release.
export const STALE_DB_AGE_SECONDS = 29 * 86_400;

export const MAX_BATCH_BODY_BYTES = 4_096;
export const MAX_BATCH_IPS = 20;
export const MAX_MCP_BODY_BYTES = 8_192;

export const DEFAULT_UPSTREAM_TIMEOUT_MS = 2_500;
export const MIN_UPSTREAM_TIMEOUT_MS = 200;
export const MAX_UPSTREAM_TIMEOUT_MS = 10_000;

export const DEFAULT_CALLER_LABEL = "geoip-worker";
export const ALLOWED_PURPOSES = ["web_ui", "ext_popup", "api", "mcp"] as const;

export const CACHE_ORIGIN = "https://cache.internal";

export const MCP_PROTOCOL_VERSION = "2025-03-26";
export const MCP_SERVER_NAME = "solarhell-geoip";
export const MCP_SERVER_VERSION = "1.0.0";
