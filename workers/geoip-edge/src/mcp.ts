import {
  COARSE_LOCATION_NOTICE,
  MAX_BATCH_IPS,
  MAX_MCP_BODY_BYTES,
  MAXMIND_ATTRIBUTION,
  MCP_PROTOCOL_VERSION,
  MCP_SERVER_NAME,
  MCP_SERVER_VERSION,
} from "./constants.js";
import { buildCorsHeaders, checkRateLimit, extractClientIp, readBoundedBody } from "./http.js";
import { parseIpLiteral } from "./ip.js";
import { type LookupDeps, lookupBatchIps, lookupSingleIp } from "./lookup.js";
import type { GeoRecord, ParsedIp } from "./types.js";

const ALLOWED_RPC_METHODS = new Set(["initialize", "ping", "tools/list", "tools/call"]);

interface JsonRpcRequest {
  jsonrpc?: unknown;
  id?: string | number | null;
  method?: unknown;
  params?: unknown;
}

const MCP_TOOLS = [
  {
    name: "lookup_ip",
    description: `Look up authoritative geolocation and ASN/ISP metadata for a single IPv4 or IPv6 literal (strict IP literals only; hostnames/URLs are rejected). ${COARSE_LOCATION_NOTICE} ${MAXMIND_ATTRIBUTION}`,
    inputSchema: {
      type: "object",
      additionalProperties: false,
      required: ["ip"],
      properties: {
        ip: {
          type: "string",
          description: "Canonical or standard IPv4 or IPv6 literal (e.g. '8.8.8.8' or '2001:4860:4860::8888'). Hostnames and URLs are rejected.",
        },
      },
    },
    annotations: {
      readOnlyHint: true,
      destructiveHint: false,
      idempotentHint: true,
      openWorldHint: false,
    },
  },
  {
    name: "batch_lookup_ips",
    description: `Look up geolocation and ASN/ISP metadata for up to ${MAX_BATCH_IPS} IPv4 or IPv6 literals in one request (deduplicated, non-public IPs classified locally). ${COARSE_LOCATION_NOTICE} ${MAXMIND_ATTRIBUTION}`,
    inputSchema: {
      type: "object",
      additionalProperties: false,
      required: ["ips"],
      properties: {
        ips: {
          type: "array",
          minItems: 1,
          maxItems: MAX_BATCH_IPS,
          items: {
            type: "string",
            description: "Strict IPv4 or IPv6 literal.",
          },
          description: `Array of 1 to ${MAX_BATCH_IPS} IPv4/IPv6 literals.`,
        },
      },
    },
    annotations: {
      readOnlyHint: true,
      destructiveHint: false,
      idempotentHint: true,
      openWorldHint: false,
    },
  },
] as const;

function rpcResponse(
  body: unknown,
  status: number,
  env: Env,
  extraHeaders?: Record<string, string>,
): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      "Content-Type": "application/json; charset=utf-8",
      "Cache-Control": "no-store",
      "X-Content-Type-Options": "nosniff",
      ...buildCorsHeaders(env),
      ...extraHeaders,
    },
  });
}

function rpcError(
  id: string | number | null,
  code: number,
  message: string,
  env: Env,
  status = 200,
  data?: Record<string, unknown>,
  extraHeaders?: Record<string, string>,
): Response {
  return rpcResponse(
    {
      jsonrpc: "2.0",
      id,
      error: {
        code,
        message,
        data: {
          ...(data ?? {}),
          attribution: MAXMIND_ATTRIBUTION,
        },
      },
    },
    status,
    env,
    extraHeaders,
  );
}

function attachCoordinateNotice(record: GeoRecord): Record<string, unknown> {
  if (record.latitude !== null && record.longitude !== null) {
    return {
      ...record,
      location_notice: COARSE_LOCATION_NOTICE,
    };
  }
  return { ...record };
}

export async function handleMcpRequest(request: Request, deps: LookupDeps): Promise<Response> {
  const { env } = deps;

  if (request.method === "GET") {
    return rpcResponse(
      {
        error: {
          code: "method_not_allowed",
          message: "Stateless MCP endpoint accepts POST requests only (SSE is disabled).",
        },
        attribution: MAXMIND_ATTRIBUTION,
      },
      405,
      env,
      { Allow: "POST, OPTIONS" },
    );
  }

  if (request.method !== "POST") {
    return rpcResponse(
      {
        error: {
          code: "method_not_allowed",
          message: `Method ${request.method} is not allowed on /mcp.`,
        },
        attribution: MAXMIND_ATTRIBUTION,
      },
      405,
      env,
      { Allow: "POST, OPTIONS" },
    );
  }

  const contentType = (request.headers.get("Content-Type") ?? "").toLowerCase();
  if (!contentType.includes("application/json")) {
    return rpcResponse(
      {
        error: {
          code: "unsupported_media_type",
          message: "Content-Type must be application/json.",
        },
        attribution: MAXMIND_ATTRIBUTION,
      },
      415,
      env,
    );
  }

  const bodyRes = await readBoundedBody(request, MAX_MCP_BODY_BYTES);
  if (!bodyRes.ok) {
    return rpcResponse(
      {
        error: {
          code: bodyRes.code,
          message: bodyRes.message,
        },
        attribution: MAXMIND_ATTRIBUTION,
      },
      413,
      env,
    );
  }

  let parsed: unknown;
  try {
    parsed = JSON.parse(bodyRes.text);
  } catch {
    return rpcError(null, -32700, "Parse error: invalid JSON body", env, 400);
  }

  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    return rpcError(null, -32600, "Invalid Request: expected a single JSON-RPC 2.0 object", env, 400);
  }

  const req = parsed as JsonRpcRequest;
  const id =
    typeof req.id === "string" || typeof req.id === "number" || req.id === null
      ? req.id
      : null;

  if (req.jsonrpc !== "2.0" || typeof req.method !== "string" || req.method.length === 0) {
    return rpcError(id, -32600, "Invalid Request: jsonrpc must be '2.0' and method must be a non-empty string", env, 400);
  }

  // Accept standard MCP initialized notification (no id) cleanly so Streamable HTTP clients complete handshake.
  if (req.method === "notifications/initialized" && req.id === undefined) {
    return new Response(null, {
      status: 202,
      headers: {
        "Cache-Control": "no-store",
        ...buildCorsHeaders(env),
      },
    });
  }

  if (!ALLOWED_RPC_METHODS.has(req.method)) {
    return rpcError(
      id,
      -32601,
      `Method not found: '${req.method}'. Allowed methods: initialize, ping, tools/list, tools/call.`,
      env,
      200,
    );
  }

  switch (req.method) {
    case "initialize":
      return rpcResponse(
        {
          jsonrpc: "2.0",
          id,
          result: {
            protocolVersion: MCP_PROTOCOL_VERSION,
            capabilities: {
              tools: {
                listChanged: false,
              },
            },
            serverInfo: {
              name: MCP_SERVER_NAME,
              version: MCP_SERVER_VERSION,
            },
            instructions: `Use lookup_ip or batch_lookup_ips with strict IPv4/IPv6 literals only (no hostnames or URLs). ${COARSE_LOCATION_NOTICE} ${MAXMIND_ATTRIBUTION}`,
          },
        },
        200,
        env,
      );

    case "ping":
      return rpcResponse({ jsonrpc: "2.0", id, result: {} }, 200, env);

    case "tools/list":
      return rpcResponse(
        {
          jsonrpc: "2.0",
          id,
          result: {
            tools: MCP_TOOLS,
          },
        },
        200,
        env,
      );

    case "tools/call":
      return handleToolCall(request, id, req.params, deps);

    default:
      return rpcError(id, -32601, "Method not found", env, 200);
  }
}

async function handleToolCall(
  request: Request,
  id: string | number | null,
  params: unknown,
  deps: LookupDeps,
): Promise<Response> {
  const { env } = deps;
  if (!params || typeof params !== "object" || Array.isArray(params)) {
    return rpcError(id, -32602, "Invalid params: expected an object with 'name' and 'arguments'", env);
  }

  const p = params as { name?: unknown; arguments?: unknown };
  if (typeof p.name !== "string") {
    return rpcError(id, -32602, "Invalid params: tool 'name' must be a string", env);
  }

  const args = p.arguments;
  if (!args || typeof args !== "object" || Array.isArray(args)) {
    return rpcError(id, -32602, "Invalid params: 'arguments' must be an object", env);
  }

  const clientIp = extractClientIp(request);

  if (p.name === "lookup_ip") {
    const allowedKeys = Object.keys(args);
    if (allowedKeys.some((k) => k !== "ip")) {
      return rpcError(id, -32602, "Invalid params: unexpected argument keys for lookup_ip", env);
    }
    const rawIp = (args as { ip?: unknown }).ip;
    if (typeof rawIp !== "string") {
      return rpcError(id, -32602, "Invalid params: 'ip' must be a string IPv4 or IPv6 literal", env);
    }
    const parsedIp = parseIpLiteral(rawIp);
    if (!parsedIp) {
      return rpcError(
        id,
        -32602,
        "Invalid params: 'ip' must be a valid IPv4 or IPv6 literal (hostnames, URLs, ports, and CIDRs are rejected)",
        env,
      );
    }

    const allowed = await checkRateLimit(env.RATE_LIMITER_SINGLE, "single", clientIp);
    if (!allowed) {
      return rpcError(
        id,
        -32029,
        "Rate limit exceeded. Please retry later.",
        env,
        429,
        { retry_after_seconds: 60 },
        { "Retry-After": "60" },
      );
    }

    const outcome = await lookupSingleIp(
      parsedIp,
      { purpose: "mcp", allowCfFallback: false },
      deps,
    );

    if (!outcome.ok) {
      const payload = {
        error: {
          code: outcome.code,
          message: outcome.message,
          retryable: outcome.status === 503,
        },
        attribution: MAXMIND_ATTRIBUTION,
      };
      return rpcResponse(
        {
          jsonrpc: "2.0",
          id,
          result: {
            isError: true,
            content: [{ type: "text", text: JSON.stringify(payload, null, 2) }],
            structuredContent: payload,
          },
        },
        200,
        env,
      );
    }

    const structured = attachCoordinateNotice(outcome.record);
    return rpcResponse(
      {
        jsonrpc: "2.0",
        id,
        result: {
          content: [{ type: "text", text: JSON.stringify(structured, null, 2) }],
          structuredContent: structured,
        },
      },
      200,
      env,
    );
  }

  if (p.name === "batch_lookup_ips") {
    const allowedKeys = Object.keys(args);
    if (allowedKeys.some((k) => k !== "ips")) {
      return rpcError(id, -32602, "Invalid params: unexpected argument keys for batch_lookup_ips", env);
    }
    const rawIps = (args as { ips?: unknown }).ips;
    if (!Array.isArray(rawIps) || rawIps.length === 0 || rawIps.length > MAX_BATCH_IPS) {
      return rpcError(
        id,
        -32602,
        `Invalid params: 'ips' must be an array of 1 to ${MAX_BATCH_IPS} IP literal strings`,
        env,
      );
    }

    const parsedList: ParsedIp[] = [];
    const invalidEntries: string[] = [];
    for (const item of rawIps) {
      if (typeof item !== "string") {
        return rpcError(id, -32602, "Invalid params: every element of 'ips' must be a string", env);
      }
      const pIp = parseIpLiteral(item);
      if (!pIp) {
        invalidEntries.push(item.slice(0, 64));
      } else {
        parsedList.push(pIp);
      }
    }
    if (invalidEntries.length > 0) {
      return rpcError(
        id,
        -32602,
        "Invalid params: all 'ips' entries must be valid IPv4 or IPv6 literals",
        env,
        200,
        { invalid_ips: invalidEntries },
      );
    }

    const allowed = await checkRateLimit(env.RATE_LIMITER_BATCH, "batch", clientIp);
    if (!allowed) {
      return rpcError(
        id,
        -32029,
        "Batch rate limit exceeded. Please retry later.",
        env,
        429,
        { retry_after_seconds: 60 },
        { "Retry-After": "60" },
      );
    }

    const { response, allPublicUpstreamsFailed } = await lookupBatchIps(parsedList, "mcp", deps);
    const structured = {
      ...response,
      location_notice: COARSE_LOCATION_NOTICE,
    };
    return rpcResponse(
      {
        jsonrpc: "2.0",
        id,
        result: {
          isError: allPublicUpstreamsFailed,
          content: [{ type: "text", text: JSON.stringify(structured, null, 2) }],
          structuredContent: structured,
        },
      },
      200,
      env,
    );
  }

  return rpcError(
    id,
    -32602,
    `Unknown tool: '${p.name}'. Available tools: lookup_ip, batch_lookup_ips.`,
    env,
  );
}
