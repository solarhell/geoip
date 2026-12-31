import { MAXMIND_ATTRIBUTION } from "./constants.js";
import type { GeoRecord, IpScope, ParsedIp } from "./types.js";

const IPV4_OCTET_RE = /^(0|[1-9][0-9]{0,2})$/;
const IPV6_HEXTET_RE = /^[0-9a-fA-F]{1,4}$/;
const MAX_IP_LITERAL_LEN = 45; // Max full IPv6 with embedded IPv4: 0000:0000:0000:0000:0000:ffff:255.255.255.255

/**
 * Strictly parses an IPv4 or IPv6 literal without DNS resolution or relaxed
 * octal/hex/integer forms. Unmaps IPv4-mapped IPv6 addresses (::ffff:a.b.c.d)
 * to canonical IPv4 and computes RFC 5952 canonical strings and IPv6 /64 keys.
 */
export function parseIpLiteral(raw: string): ParsedIp | null {
  if (typeof raw !== "string") {
    return null;
  }
  const trimmed = raw.trim();
  if (trimmed.length === 0 || trimmed.length > MAX_IP_LITERAL_LEN) {
    return null;
  }

  // Reject brackets, zone IDs, CIDR slashes, ports, URLs, or inner whitespace.
  if (trimmed.includes(":") && !trimmed.includes("/")) {
    const hextets = parseIpv6Hextets(trimmed);
    if (!hextets) {
      return null;
    }
    // Unmap IPv4-mapped IPv6 (::ffff:0:0/96) to canonical IPv4.
    if (
      hextets[0] === 0 &&
      hextets[1] === 0 &&
      hextets[2] === 0 &&
      hextets[3] === 0 &&
      hextets[4] === 0 &&
      hextets[5] === 0xffff
    ) {
      const a = (hextets[6]! >> 8) & 0xff;
      const b = hextets[6]! & 0xff;
      const c = (hextets[7]! >> 8) & 0xff;
      const d = hextets[7]! & 0xff;
      return buildParsedIpv4([a, b, c, d]);
    }
    return buildParsedIpv6(hextets);
  }

  const octets = parseIpv4Octets(trimmed);
  if (!octets) {
    return null;
  }
  return buildParsedIpv4(octets);
}

function parseIpv4Octets(input: string): [number, number, number, number] | null {
  const parts = input.split(".");
  if (parts.length !== 4) {
    return null;
  }
  const out: number[] = [];
  for (const part of parts) {
    if (!IPV4_OCTET_RE.test(part)) {
      return null;
    }
    const n = Number(part);
    if (!Number.isInteger(n) || n < 0 || n > 255) {
      return null;
    }
    out.push(n);
  }
  return [out[0]!, out[1]!, out[2]!, out[3]!];
}

function parseIpv6Hextets(input: string): number[] | null {
  // Reject leading/trailing single colon (e.g. ":1" or "1:")
  if (
    (input.startsWith(":") && !input.startsWith("::")) ||
    (input.endsWith(":") && !input.endsWith("::"))
  ) {
    return null;
  }

  const doubleColonParts = input.split("::");
  if (doubleColonParts.length > 2) {
    return null;
  }

  const parseSegment = (segment: string, allowEmbeddedIpv4: boolean): number[] | null => {
    if (segment === "") {
      return [];
    }
    const tokens = segment.split(":");
    const hextets: number[] = [];
    for (let i = 0; i < tokens.length; i++) {
      const token = tokens[i]!;
      if (token === "") {
        return null;
      }
      if (token.includes(".")) {
        if (!allowEmbeddedIpv4 || i !== tokens.length - 1) {
          return null;
        }
        const octets = parseIpv4Octets(token);
        if (!octets) {
          return null;
        }
        hextets.push((octets[0] << 8) | octets[1], (octets[2] << 8) | octets[3]);
      } else {
        if (!IPV6_HEXTET_RE.test(token)) {
          return null;
        }
        hextets.push(Number.parseInt(token, 16));
      }
    }
    return hextets;
  };

  if (doubleColonParts.length === 1) {
    const hextets = parseSegment(doubleColonParts[0]!, true);
    if (!hextets || hextets.length !== 8) {
      return null;
    }
    return hextets;
  }

  const left = parseSegment(doubleColonParts[0]!, false);
  const right = parseSegment(doubleColonParts[1]!, true);
  if (!left || !right) {
    return null;
  }
  const missing = 8 - (left.length + right.length);
  // "::" must compress at least one 16-bit group (strict RFC 4291 / netip parity)
  if (missing < 1) {
    return null;
  }
  return [...left, ...new Array<number>(missing).fill(0), ...right];
}

/**
 * Formats 8 16-bit hextets into canonical RFC 5952 IPv6 string.
 */
export function formatIpv6Canonical(hextets: readonly number[]): string {
  let bestStart = -1;
  let bestLen = 0;
  let curStart = -1;
  let curLen = 0;

  for (let i = 0; i < 8; i++) {
    if (hextets[i] === 0) {
      if (curStart === -1) {
        curStart = i;
        curLen = 1;
      } else {
        curLen++;
      }
      if (curLen > bestLen) {
        bestStart = curStart;
        bestLen = curLen;
      }
    } else {
      curStart = -1;
      curLen = 0;
    }
  }

  // RFC 5952 section 4.2.2: do not shorten a single 16-bit 0 field.
  if (bestLen < 2) {
    return hextets.map((h) => h.toString(16)).join(":");
  }

  const left = hextets
    .slice(0, bestStart)
    .map((h) => h.toString(16))
    .join(":");
  const right = hextets
    .slice(bestStart + bestLen)
    .map((h) => h.toString(16))
    .join(":");
  return `${left}::${right}`;
}

function classifyIpv4(octets: [number, number, number, number]): {
  isPrivate: boolean;
  scope: IpScope;
} {
  const [a, b, c, d] = octets;

  // 0.0.0.0/32 Unspecified; rest of 0.0.0.0/8 "This network" (RFC 1122)
  if (a === 0) {
    return b === 0 && c === 0 && d === 0
      ? { isPrivate: true, scope: "unspecified" }
      : { isPrivate: true, scope: "reserved" };
  }
  // 10.0.0.0/8 RFC 1918
  if (a === 10) {
    return { isPrivate: true, scope: "private" };
  }
  // 100.64.0.0/10 Shared Address Space / CGNAT (RFC 6598)
  if (a === 100 && b >= 64 && b <= 127) {
    return { isPrivate: true, scope: "cgnat" };
  }
  // 127.0.0.0/8 Loopback (RFC 1122)
  if (a === 127) {
    return { isPrivate: true, scope: "loopback" };
  }
  // 169.254.0.0/16 Link-Local (RFC 3927)
  if (a === 169 && b === 254) {
    return { isPrivate: true, scope: "link_local" };
  }
  // 172.16.0.0/12 RFC 1918
  if (a === 172 && b >= 16 && b <= 31) {
    return { isPrivate: true, scope: "private" };
  }
  // 192.0.0.0/24 IETF Protocol Assignments (RFC 6890)
  if (a === 192 && b === 0 && c === 0) {
    return { isPrivate: true, scope: "reserved" };
  }
  // 192.0.2.0/24 TEST-NET-1 (RFC 5737)
  if (a === 192 && b === 0 && c === 2) {
    return { isPrivate: true, scope: "documentation" };
  }
  // 192.168.0.0/16 RFC 1918
  if (a === 192 && b === 168) {
    return { isPrivate: true, scope: "private" };
  }
  // 198.18.0.0/15 Benchmarking (RFC 2544)
  if (a === 198 && (b === 18 || b === 19)) {
    return { isPrivate: true, scope: "benchmarking" };
  }
  // 198.51.100.0/24 TEST-NET-2 (RFC 5737)
  if (a === 198 && b === 51 && c === 100) {
    return { isPrivate: true, scope: "documentation" };
  }
  // 203.0.113.0/24 TEST-NET-3 (RFC 5737)
  if (a === 203 && b === 0 && c === 113) {
    return { isPrivate: true, scope: "documentation" };
  }
  // 224.0.0.0/24 Link-Local Multicast (matches geoipd resolver)
  if (a === 224 && b === 0 && c === 0) {
    return { isPrivate: true, scope: "link_local" };
  }
  // 224.0.0.0/4 Multicast (RFC 5771)
  if (a >= 224 && a <= 239) {
    return { isPrivate: true, scope: "multicast" };
  }
  // 255.255.255.255/32 Limited Broadcast
  if (a === 255 && b === 255 && c === 255 && d === 255) {
    return { isPrivate: true, scope: "broadcast" };
  }
  // 240.0.0.0/4 Reserved for Future Use (RFC 1112)
  if (a >= 240) {
    return { isPrivate: true, scope: "reserved" };
  }

  return { isPrivate: false, scope: "public" };
}

function classifyIpv6(hextets: readonly number[]): {
  isPrivate: boolean;
  scope: IpScope;
} {
  const [h0, h1, h2, h3, h4, h5, h6, h7] = hextets as [
    number,
    number,
    number,
    number,
    number,
    number,
    number,
    number,
  ];

  // ::/128 Unspecified
  if (h0 === 0 && h1 === 0 && h2 === 0 && h3 === 0 && h4 === 0 && h5 === 0 && h6 === 0 && h7 === 0) {
    return { isPrivate: true, scope: "unspecified" };
  }
  // ::1/128 Loopback
  if (h0 === 0 && h1 === 0 && h2 === 0 && h3 === 0 && h4 === 0 && h5 === 0 && h6 === 0 && h7 === 1) {
    return { isPrivate: true, scope: "loopback" };
  }
  // fc00::/7 Unique Local Address (RFC 4193)
  if ((h0 & 0xfe00) === 0xfc00) {
    return { isPrivate: true, scope: "private" };
  }
  // fe80::/10 Link-Local Unicast (RFC 4291)
  if ((h0 & 0xffc0) === 0xfe80) {
    return { isPrivate: true, scope: "link_local" };
  }
  // ff00::/8 Multicast (ff02::/16 and ff12::/16 link-local multicast match geoipd)
  if ((h0 & 0xff00) === 0xff00) {
    if ((h0 & 0x000f) === 0x0002) {
      return { isPrivate: true, scope: "link_local" };
    }
    return { isPrivate: true, scope: "multicast" };
  }
  // 100::/64 Discard-Only (RFC 6666)
  if (h0 === 0x0100 && h1 === 0 && h2 === 0 && h3 === 0) {
    return { isPrivate: true, scope: "discard" };
  }
  // 2001:db8::/32 Documentation (RFC 3849)
  if (h0 === 0x2001 && h1 === 0x0db8) {
    return { isPrivate: true, scope: "documentation" };
  }
  // 3fff::/20 Documentation (RFC 9637)
  if (h0 === 0x3fff && (h1 & 0xf000) === 0) {
    return { isPrivate: true, scope: "documentation" };
  }
  // 2001:2::/48 Benchmarking (RFC 5180)
  if (h0 === 0x2001 && h1 === 0x0002 && h2 === 0) {
    return { isPrivate: true, scope: "benchmarking" };
  }
  // 2001:10::/28 ORCHID & 2001:20::/28 ORCHIDv2 (RFC 4843 / RFC 7343)
  if (h0 === 0x2001 && ((h1 & 0xfff0) === 0x0010 || (h1 & 0xfff0) === 0x0020)) {
    return { isPrivate: true, scope: "reserved" };
  }
  // 2000::/3 Global Unicast
  if ((h0 & 0xe000) === 0x2000) {
    return { isPrivate: false, scope: "public" };
  }

  // Anything outside 2000::/3 (e.g. 64:ff9b::/96 NAT64, fec0::/10 deprecated site-local, etc.)
  return { isPrivate: true, scope: "reserved" };
}

function buildParsedIpv4(octets: [number, number, number, number]): ParsedIp {
  const canonical = `${octets[0]}.${octets[1]}.${octets[2]}.${octets[3]}`;
  const { isPrivate, scope } = classifyIpv4(octets);
  const ipv4Int = (((octets[0] << 24) | (octets[1] << 16) | (octets[2] << 8) | octets[3]) >>> 0);
  return {
    version: 4,
    canonical,
    isPrivate,
    scope,
    cacheKey: canonical,
    rateLimitKey: canonical,
    ipv4Int,
  };
}

function buildParsedIpv6(hextets: readonly number[]): ParsedIp {
  const canonical = formatIpv6Canonical(hextets);
  const { isPrivate, scope } = classifyIpv6(hextets);
  const prefix64 = `${formatIpv6Canonical([
    hextets[0]!,
    hextets[1]!,
    hextets[2]!,
    hextets[3]!,
    0,
    0,
    0,
    0,
  ])}/64`;
  const ipv6Words: [number, number, number, number] = [
    (((hextets[0]! << 16) | hextets[1]!) >>> 0),
    (((hextets[2]! << 16) | hextets[3]!) >>> 0),
    (((hextets[4]! << 16) | hextets[5]!) >>> 0),
    (((hextets[6]! << 16) | hextets[7]!) >>> 0),
  ];
  return {
    version: 6,
    canonical,
    isPrivate,
    scope,
    cacheKey: prefix64,
    rateLimitKey: prefix64,
    prefix64,
    ipv6Words,
  };
}

/**
 * Constructs a zero-latency local GeoRecord for non-public / RFC-special IPs.
 */
export function buildRfcSpecialRecord(parsed: ParsedIp): GeoRecord {
  return {
    ip: parsed.canonical,
    country: "",
    country_name: "",
    region: "",
    region_name: "",
    city: "",
    city_name_zh: "",
    subdivision_code: "",
    timezone: "",
    latitude: null,
    longitude: null,
    accuracy_radius: null,
    asn: null,
    asn_org: "",
    isp: "",
    source: "rfc_special",
    db_edition: "",
    db_epoch: null,
    db_stale: false,
    is_anycast: false,
    is_private: true,
    ip_scope: parsed.scope,
    degraded: false,
    attribution: MAXMIND_ATTRIBUTION,
  };
}
