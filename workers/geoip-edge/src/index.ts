import { MAX_BATCH_BODY_BYTES, MAX_BATCH_IPS, MAXMIND_ATTRIBUTION } from "./constants.js";
import {
  buildCorsHeaders,
  checkRateLimit,
  detectPurpose,
  errorJsonResponse,
  extractClientIp,
  jsonResponse,
  negotiateFormat,
  readBoundedBody,
} from "./http.js";
import { parseIpLiteral } from "./ip.js";
import { renderLlmsTxt } from "./llms.js";
import { type LookupDeps, lookupBatchIps, lookupSingleIp } from "./lookup.js";
import { handleMcpRequest } from "./mcp.js";
import {
  HTML_SECURITY_HEADERS,
  renderHtmlPage,
  renderPlainText,
  renderPlainTextError,
} from "./render.js";
import type { ParsedIp } from "./types.js";
import { getConfiguredOrigins } from "./upstream.js";

export interface RuntimeOverrides {
  fetchFn?: typeof fetch;
  cache?: Cache;
  nowSec?: number;
}

function resolveDefaultCache(override?: Cache): Cache {
  if (override) {
    return override;
  }
  return caches.default;
}

export function createWorkerHandler(overrides?: RuntimeOverrides): ExportedHandler<Env> {
  return {
    async fetch(request: Request, env: Env, ctx: ExecutionContext): Promise<Response> {
      const url = new URL(request.url);

      try {
        // Complete CORS preflight support across all routes (MV3 extensions, web apps, MCP clients).
        if (request.method === "OPTIONS") {
          return new Response(null, {
            status: 204,
            headers: {
              ...buildCorsHeaders(env),
              "Cache-Control": "no-store",
            },
          });
        }

        const deps: LookupDeps = {
          env,
          ctx,
          cache: resolveDefaultCache(overrides?.cache),
          fetchFn: overrides?.fetchFn,
          nowSec: overrides?.nowSec,
        };

        // 1. /llms.txt (Agent discovery & MaxMind attribution)
        if (url.pathname === "/llms.txt") {
          if (request.method !== "GET" && request.method !== "HEAD") {
            return errorJsonResponse("method_not_allowed", "Use GET /llms.txt", 405, env, undefined, {
              Allow: "GET, HEAD, OPTIONS",
            });
          }
          return new Response(request.method === "HEAD" ? null : renderLlmsTxt(url.origin), {
            status: 200,
            headers: {
              "Content-Type": "text/plain; charset=utf-8",
              "Cache-Control": "public, max-age=3600",
              "X-Content-Type-Options": "nosniff",
              ...buildCorsHeaders(env),
            },
          });
        }

        // 2. Stateless Streamable HTTP MCP endpoint (/mcp)
        if (url.pathname === "/mcp") {
          return await handleMcpRequest(request, deps);
        }

        // 3. Lightweight Worker health check (never exposes geoipd /status or /metrics)
        if (url.pathname === "/healthz") {
          if (request.method !== "GET" && request.method !== "HEAD") {
            return errorJsonResponse("method_not_allowed", "Use GET /healthz", 405, env, undefined, {
              Allow: "GET, HEAD, OPTIONS",
            });
          }
          const hasR2 = Boolean(env.GEOIP_R2);
          const originsCount = getConfiguredOrigins(env).length;
          const backend =
            hasR2 && originsCount > 0
              ? "r2+origin"
              : hasR2
                ? "r2"
                : originsCount > 0
                  ? "origin"
                  : "cf_fallback";
          return jsonResponse(
            {
              status: "ok",
              service: "geoip-edge",
              backend,
              r2_bound: hasR2,
              origins_configured: originsCount,
              attribution: MAXMIND_ATTRIBUTION,
            },
            200,
            env,
            { "Cache-Control": "no-store" },
          );
        }

        // 4. Web UI & content-negotiated lookup (GET / and GET /?ip=...)
        if (url.pathname === "/") {
          if (request.method !== "GET" && request.method !== "HEAD") {
            return errorJsonResponse("method_not_allowed", "Use GET /", 405, env, undefined, {
              Allow: "GET, HEAD, OPTIONS",
            });
          }
          return await handleRootLookup(request, url, deps);
        }

        // 5. REST API: caller's own IP (GET /api/v1/ip)
        if (url.pathname === "/api/v1/ip" || url.pathname === "/api/v1/ip/") {
          if (request.method !== "GET") {
            return errorJsonResponse("method_not_allowed", "Use GET /api/v1/ip", 405, env, undefined, {
              Allow: "GET, OPTIONS",
            });
          }
          return await handleSelfIpApi(request, url, deps);
        }

        // 6. REST API: specified IP (GET /api/v1/ip/:ip)
        if (url.pathname.startsWith("/api/v1/ip/")) {
          if (request.method !== "GET") {
            return errorJsonResponse(
              "method_not_allowed",
              "Use GET /api/v1/ip/:ip",
              405,
              env,
              undefined,
              { Allow: "GET, OPTIONS" },
            );
          }
          const rawSegment = url.pathname.slice("/api/v1/ip/".length);
          return await handleSpecifiedIpApi(request, url, rawSegment, deps);
        }

        // 7. REST API: batch lookup (POST /api/v1/batch)
        if (url.pathname === "/api/v1/batch") {
          if (request.method !== "POST") {
            return errorJsonResponse(
              "method_not_allowed",
              "Use POST /api/v1/batch",
              405,
              env,
              undefined,
              { Allow: "POST, OPTIONS" },
            );
          }
          return await handleBatchApi(request, url, deps);
        }

        // Explicitly reject all other paths (including /status, /metrics, /geoip.v1.*).
        return errorJsonResponse("not_found", `Endpoint ${url.pathname} not found`, 404, env);
      } catch (error) {
        const message = error instanceof Error ? error.message : String(error);
        console.error(
          JSON.stringify({
            event: "geoip_edge_unhandled_error",
            method: request.method,
            path: url.pathname,
            error: message,
          }),
        );
        return errorJsonResponse("internal_error", "Internal server error", 500, env);
      }
    },
  };
}

async function handleRootLookup(
  request: Request,
  url: URL,
  deps: LookupDeps,
): Promise<Response> {
  const { env } = deps;
  const format = negotiateFormat(request, url);
  const clientIp = extractClientIp(request);

  const allowed = await checkRateLimit(env.RATE_LIMITER_SINGLE, "single", clientIp);
  if (!allowed) {
    return renderFormattedError(
      format,
      url.origin,
      429,
      "rate_limited",
      "Rate limit exceeded. Please retry after 60 seconds.",
      true,
      env,
      { "Retry-After": "60" },
    );
  }

  const rawQueryIp = url.searchParams.get("ip");
  const isSelf = rawQueryIp === null || rawQueryIp.trim() === "";

  let targetIp: ParsedIp | null;
  if (isSelf) {
    targetIp = clientIp;
    if (!targetIp) {
      return renderFormattedError(
        format,
        url.origin,
        400,
        "missing_client_ip",
        "Unable to determine caller IP (CF-Connecting-IP header missing). Specify ?ip=<IP> to look up a specific address.",
        true,
        env,
      );
    }
  } else {
    targetIp = parseIpLiteral(rawQueryIp);
    if (!targetIp) {
      return renderFormattedError(
        format,
        url.origin,
        400,
        "invalid_ip",
        "Invalid IP address. Provide a valid IPv4 or IPv6 literal (hostnames and URLs are not permitted).",
        false,
        env,
        undefined,
        rawQueryIp.trim(),
      );
    }
  }

  const defaultPurpose = format === "html" ? "web_ui" : "api";
  const purpose = detectPurpose(request, url, defaultPurpose);
  const outcome = await lookupSingleIp(
    targetIp,
    {
      purpose,
      allowCfFallback: isSelf,
      cf: request.cf as IncomingRequestCfProperties | undefined,
    },
    deps,
  );

  if (!outcome.ok) {
    return renderFormattedError(
      format,
      url.origin,
      outcome.status,
      outcome.code,
      outcome.message,
      isSelf,
      env,
      undefined,
      targetIp.canonical,
    );
  }

  // Self-IP responses MUST NEVER be stored by any shared or browser cache.
  const cacheControl =
    isSelf || outcome.degraded || outcome.record.db_stale
      ? "private, no-store"
      : "public, max-age=300";

  const commonHeaders: Record<string, string> = {
    "Cache-Control": cacheControl,
    Vary: "Accept, User-Agent",
    "X-GeoIP-Cache": outcome.cacheStatus,
    ...(outcome.degraded ? { "X-GeoIP-Degraded": "true" } : {}),
    ...(outcome.record.db_stale ? { "X-GeoIP-DB-Stale": "true" } : {}),
  };

  if (format === "json") {
    return jsonResponse(outcome.record, 200, env, commonHeaders);
  }

  if (format === "text") {
    const body = request.method === "HEAD" ? null : renderPlainText(outcome.record, isSelf);
    return new Response(body, {
      status: 200,
      headers: {
        "Content-Type": "text/plain; charset=utf-8",
        "X-Content-Type-Options": "nosniff",
        ...buildCorsHeaders(env),
        ...commonHeaders,
      },
    });
  }

  const html =
    request.method === "HEAD"
      ? null
      : renderHtmlPage({
          origin: url.origin,
          queryIp: isSelf ? undefined : targetIp.canonical,
          isSelf,
          record: outcome.record,
          cacheStatus: outcome.cacheStatus,
        });
  return new Response(html, {
    status: 200,
    headers: {
      ...HTML_SECURITY_HEADERS,
      ...buildCorsHeaders(env),
      ...commonHeaders,
    },
  });
}

function renderFormattedError(
  format: "html" | "json" | "text",
  origin: string,
  status: number,
  code: string,
  message: string,
  isSelf: boolean,
  env: Env,
  extraHeaders?: Record<string, string>,
  queryIp?: string,
): Response {
  const baseHeaders: Record<string, string> = {
    "Cache-Control": "private, no-store",
    Vary: "Accept, User-Agent",
    ...extraHeaders,
  };

  if (format === "json") {
    return errorJsonResponse(
      code,
      message,
      status,
      env,
      status === 503 ? { retryable: true } : undefined,
      baseHeaders,
    );
  }

  if (format === "text") {
    return new Response(renderPlainTextError(code, message), {
      status,
      headers: {
        "Content-Type": "text/plain; charset=utf-8",
        "X-Content-Type-Options": "nosniff",
        ...buildCorsHeaders(env),
        ...baseHeaders,
      },
    });
  }

  return new Response(
    renderHtmlPage({
      origin,
      queryIp,
      isSelf,
      error: { status, code, message },
    }),
    {
      status,
      headers: {
        ...HTML_SECURITY_HEADERS,
        ...buildCorsHeaders(env),
        ...baseHeaders,
      },
    },
  );
}

async function handleSelfIpApi(
  request: Request,
  url: URL,
  deps: LookupDeps,
): Promise<Response> {
  const { env } = deps;
  const clientIp = extractClientIp(request);

  const allowed = await checkRateLimit(env.RATE_LIMITER_SINGLE, "single", clientIp);
  if (!allowed) {
    return errorJsonResponse(
      "rate_limited",
      "Rate limit exceeded. Please retry after 60 seconds.",
      429,
      env,
      { retry_after_seconds: 60 },
      { "Retry-After": "60", "Cache-Control": "private, no-store" },
    );
  }

  if (!clientIp) {
    return errorJsonResponse(
      "missing_client_ip",
      "Unable to determine caller IP (CF-Connecting-IP header missing).",
      400,
      env,
      undefined,
      { "Cache-Control": "private, no-store" },
    );
  }

  const purpose = detectPurpose(request, url, "api");
  const outcome = await lookupSingleIp(
    clientIp,
    {
      purpose,
      allowCfFallback: true,
      cf: request.cf as IncomingRequestCfProperties | undefined,
    },
    deps,
  );

  if (!outcome.ok) {
    return errorJsonResponse(
      outcome.code,
      outcome.message,
      outcome.status,
      env,
      outcome.status === 503 ? { retryable: true } : undefined,
      { "Cache-Control": "private, no-store" },
    );
  }

  return jsonResponse(outcome.record, 200, env, {
    "Cache-Control": "private, no-store",
    "X-GeoIP-Cache": outcome.cacheStatus,
    ...(outcome.degraded ? { "X-GeoIP-Degraded": "true" } : {}),
    ...(outcome.record.db_stale ? { "X-GeoIP-DB-Stale": "true" } : {}),
  });
}

async function handleSpecifiedIpApi(
  request: Request,
  url: URL,
  rawSegment: string,
  deps: LookupDeps,
): Promise<Response> {
  const { env } = deps;
  const clientIp = extractClientIp(request);

  const allowed = await checkRateLimit(env.RATE_LIMITER_SINGLE, "single", clientIp);
  if (!allowed) {
    return errorJsonResponse(
      "rate_limited",
      "Rate limit exceeded. Please retry after 60 seconds.",
      429,
      env,
      { retry_after_seconds: 60 },
      { "Retry-After": "60" },
    );
  }

  let decoded: string;
  try {
    decoded = decodeURIComponent(rawSegment);
  } catch {
    return errorJsonResponse("invalid_ip", "Malformed URL encoding in IP path parameter.", 400, env);
  }

  if (decoded.includes("/")) {
    return errorJsonResponse(
      "invalid_ip",
      "Invalid IP address: CIDR notation and extra path segments are not allowed.",
      400,
      env,
    );
  }

  const targetIp = parseIpLiteral(decoded);
  if (!targetIp) {
    return errorJsonResponse(
      "invalid_ip",
      "Invalid IP address. Provide a valid IPv4 or IPv6 literal (hostnames and URLs are rejected).",
      400,
      env,
    );
  }

  const purpose = detectPurpose(request, url, "api");
  const outcome = await lookupSingleIp(
    targetIp,
    {
      purpose,
      allowCfFallback: false,
    },
    deps,
  );

  if (!outcome.ok) {
    return errorJsonResponse(
      outcome.code,
      outcome.message,
      outcome.status,
      env,
      outcome.status === 503 ? { retryable: true } : undefined,
    );
  }

  const cacheControl = outcome.record.db_stale ? "no-store" : "public, max-age=300";
  return jsonResponse(outcome.record, 200, env, {
    "Cache-Control": cacheControl,
    "X-GeoIP-Cache": outcome.cacheStatus,
    ...(outcome.record.db_stale ? { "X-GeoIP-DB-Stale": "true" } : {}),
  });
}

async function handleBatchApi(
  request: Request,
  url: URL,
  deps: LookupDeps,
): Promise<Response> {
  const { env } = deps;
  const clientIp = extractClientIp(request);

  const allowed = await checkRateLimit(env.RATE_LIMITER_BATCH, "batch", clientIp);
  if (!allowed) {
    return errorJsonResponse(
      "rate_limited",
      "Batch rate limit exceeded. Please retry after 60 seconds.",
      429,
      env,
      { retry_after_seconds: 60 },
      { "Retry-After": "60" },
    );
  }

  const contentType = (request.headers.get("Content-Type") ?? "").toLowerCase();
  if (!contentType.includes("application/json")) {
    return errorJsonResponse("unsupported_media_type", "Content-Type must be application/json.", 415, env);
  }

  const bodyRes = await readBoundedBody(request, MAX_BATCH_BODY_BYTES);
  if (!bodyRes.ok) {
    return errorJsonResponse(bodyRes.code, bodyRes.message, 413, env);
  }

  let parsedBody: unknown;
  try {
    parsedBody = JSON.parse(bodyRes.text);
  } catch {
    return errorJsonResponse("invalid_json", "Request body must be valid JSON.", 400, env);
  }

  if (!parsedBody || typeof parsedBody !== "object" || Array.isArray(parsedBody)) {
    return errorJsonResponse(
      "invalid_request",
      "Request body must be a JSON object with an 'ips' array.",
      400,
      env,
    );
  }

  const rawIps = (parsedBody as { ips?: unknown }).ips;
  if (!Array.isArray(rawIps) || rawIps.length === 0) {
    return errorJsonResponse(
      "invalid_request",
      "'ips' must be a non-empty array of IP literal strings.",
      400,
      env,
    );
  }
  if (rawIps.length > MAX_BATCH_IPS) {
    return errorJsonResponse(
      "batch_limit_exceeded",
      `At most ${MAX_BATCH_IPS} IP addresses are allowed per batch request.`,
      400,
      env,
      { max_ips: MAX_BATCH_IPS },
    );
  }

  const parsedList: ParsedIp[] = [];
  const invalidIps: string[] = [];
  for (const item of rawIps) {
    if (typeof item !== "string") {
      return errorJsonResponse("invalid_request", "Every element in 'ips' must be a string.", 400, env);
    }
    const parsedIp = parseIpLiteral(item);
    if (!parsedIp) {
      invalidIps.push(item.slice(0, 64));
    } else {
      parsedList.push(parsedIp);
    }
  }

  if (invalidIps.length > 0) {
    return errorJsonResponse(
      "invalid_ip",
      "All entries in 'ips' must be valid IPv4 or IPv6 literals (hostnames and URLs are rejected).",
      400,
      env,
      { invalid_ips: invalidIps },
    );
  }

  const purpose = detectPurpose(request, url, "api");
  const { response, allPublicUpstreamsFailed } = await lookupBatchIps(parsedList, purpose, deps);

  if (allPublicUpstreamsFailed) {
    return jsonResponse(
      {
        error: {
          code: "upstream_unavailable",
          message: "All upstream geoipd origins are unreachable.",
          retryable: true,
        },
        ...response,
      },
      503,
      env,
      { "Cache-Control": "private, no-store" },
    );
  }

  return jsonResponse(response, 200, env, {
    "Cache-Control": "private, no-store",
  });
}

export default createWorkerHandler();
