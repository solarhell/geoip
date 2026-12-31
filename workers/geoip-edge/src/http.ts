import { ALLOWED_PURPOSES, MAXMIND_ATTRIBUTION } from "./constants.js";
import { parseIpLiteral } from "./ip.js";
import type { GeoIPPurpose, ParsedIp } from "./types.js";

const CLI_UA_RE = /^(curl|wget|httpie|xh|fetch|python-requests|go-http-client|libcurl)\b/i;

export type BodyReadResult =
  | { ok: true; text: string; bytes: number }
  | { ok: false; status: 413; code: "payload_too_large"; message: string };

export function buildCorsHeaders(env: Env): Record<string, string> {
  const allowOrigin = env.CORS_ALLOW_ORIGIN?.trim() || "*";
  return {
    "Access-Control-Allow-Origin": allowOrigin,
    "Access-Control-Allow-Methods": "GET, POST, OPTIONS",
    "Access-Control-Allow-Headers": "Content-Type, Accept, X-GeoIP-Purpose, MCP-Protocol-Version",
    "Access-Control-Expose-Headers": "X-GeoIP-Cache, X-GeoIP-Degraded, X-GeoIP-DB-Stale, Retry-After",
    "Access-Control-Max-Age": "86400",
  };
}

export function withCors(response: Response, env: Env): Response {
  const headers = new Headers(response.headers);
  const cors = buildCorsHeaders(env);
  for (const [k, v] of Object.entries(cors)) {
    headers.set(k, v);
  }
  return new Response(response.body, {
    status: response.status,
    statusText: response.statusText,
    headers,
  });
}

export function jsonResponse(
  body: unknown,
  status: number,
  env: Env,
  extraHeaders?: Record<string, string>,
): Response {
  const headers = new Headers({
    "Content-Type": "application/json; charset=utf-8",
    "X-Content-Type-Options": "nosniff",
    ...buildCorsHeaders(env),
    ...extraHeaders,
  });
  return new Response(JSON.stringify(body), { status, headers });
}

export function errorJsonResponse(
  code: string,
  message: string,
  status: number,
  env: Env,
  details?: Record<string, unknown>,
  extraHeaders?: Record<string, string>,
): Response {
  return jsonResponse(
    {
      error: {
        code,
        message,
        ...(details ?? {}),
      },
      attribution: MAXMIND_ATTRIBUTION,
    },
    status,
    env,
    {
      "Cache-Control": "no-store",
      ...extraHeaders,
    },
  );
}

/**
 * Streams request body with a hard byte limit so unbounded payloads can never
 * exhaust Worker isolate memory.
 */
export async function readBoundedBody(request: Request, maxBytes: number): Promise<BodyReadResult> {
  const contentLengthHeader = request.headers.get("Content-Length");
  if (contentLengthHeader !== null) {
    const declared = Number.parseInt(contentLengthHeader, 10);
    if (Number.isFinite(declared) && declared > maxBytes) {
      return {
        ok: false,
        status: 413,
        code: "payload_too_large",
        message: `Request body exceeds maximum allowed size of ${maxBytes} bytes`,
      };
    }
  }

  if (!request.body) {
    return { ok: true, text: "", bytes: 0 };
  }

  const reader = request.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;

  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) {
        break;
      }
      if (!value) {
        continue;
      }
      total += value.byteLength;
      if (total > maxBytes) {
        await reader.cancel();
        return {
          ok: false,
          status: 413,
          code: "payload_too_large",
          message: `Request body exceeds maximum allowed size of ${maxBytes} bytes`,
        };
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }

  const combined = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    combined.set(chunk, offset);
    offset += chunk.byteLength;
  }

  return {
    ok: true,
    text: new TextDecoder().decode(combined),
    bytes: total,
  };
}

/**
 * Extracts caller's real IP strictly from Cloudflare's CF-Connecting-IP header.
 * Never trusts spoofable X-Forwarded-For headers.
 */
export function extractClientIp(request: Request): ParsedIp | null {
  const raw = request.headers.get("CF-Connecting-IP");
  if (!raw) {
    return null;
  }
  return parseIpLiteral(raw);
}

/**
 * Maps inbound request signals to the strict 4-value X-GeoIP-Purpose allowlist.
 */
export function detectPurpose(
  request: Request,
  url: URL,
  defaultPurpose: GeoIPPurpose,
): GeoIPPurpose {
  if (defaultPurpose === "mcp") {
    return "mcp";
  }

  const explicit = (
    request.headers.get("X-GeoIP-Purpose") ??
    url.searchParams.get("purpose") ??
    ""
  )
    .trim()
    .toLowerCase();

  if (
    explicit !== "mcp" &&
    (ALLOWED_PURPOSES as readonly string[]).includes(explicit)
  ) {
    return explicit as GeoIPPurpose;
  }

  const origin = (request.headers.get("Origin") ?? "").toLowerCase();
  if (
    origin.startsWith("chrome-extension://") ||
    origin.startsWith("moz-extension://") ||
    origin.startsWith("safari-web-extension://")
  ) {
    return "ext_popup";
  }

  return defaultPurpose;
}

export type ResponseFormat = "html" | "json" | "text";

function parseAcceptQuality(accept: string, mediaType: string): number {
  let best = -1;
  for (const rawItem of accept.split(",")) {
    const parts = rawItem.trim().split(";").map((s) => s.trim());
    const type = (parts[0] ?? "").toLowerCase();
    if (type !== mediaType) {
      continue;
    }
    let q = 1;
    for (let i = 1; i < parts.length; i++) {
      const param = parts[i]!;
      if (param.toLowerCase().startsWith("q=")) {
        const parsed = Number.parseFloat(param.slice(2));
        if (Number.isFinite(parsed) && parsed >= 0 && parsed <= 1) {
          q = parsed;
        }
      }
    }
    if (q > best) {
      best = q;
    }
  }
  return best;
}

/**
 * Negotiates output format for GET / based on ?format=, Accept header, and CLI User-Agent.
 */
export function negotiateFormat(request: Request, url: URL): ResponseFormat {
  const override = (url.searchParams.get("format") ?? "").trim().toLowerCase();
  if (override === "json") {
    return "json";
  }
  if (override === "text" || override === "txt" || override === "plain") {
    return "text";
  }
  if (override === "html") {
    return "html";
  }

  const accept = (request.headers.get("Accept") ?? "").trim();
  const qJson = parseAcceptQuality(accept, "application/json");
  const qText = parseAcceptQuality(accept, "text/plain");
  const qHtml = Math.max(
    parseAcceptQuality(accept, "text/html"),
    parseAcceptQuality(accept, "application/xhtml+xml"),
  );

  if (qJson > 0 && qJson >= qHtml && qJson >= qText) {
    return "json";
  }
  if (qText > 0 && qText > qHtml) {
    return "text";
  }
  if (qHtml > 0) {
    return "html";
  }

  const ua = (request.headers.get("User-Agent") ?? "").trim();
  if (CLI_UA_RE.test(ua)) {
    return "text";
  }

  return "html";
}

/**
 * Applies Cloudflare Workers Rate Limiting keyed by client IPv4 /32 or IPv6 /64.
 */
export async function checkRateLimit(
  limiter: RateLimit | undefined,
  bucket: "single" | "batch",
  clientIp: ParsedIp | null,
): Promise<boolean> {
  if (!limiter) {
    return true;
  }
  const key = `${bucket}:${clientIp ? clientIp.rateLimitKey : "unknown"}`;
  const result = await limiter.limit({ key });
  return result.success;
}
