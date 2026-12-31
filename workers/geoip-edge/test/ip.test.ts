import { describe, expect, it } from "vitest";
import { resolveCacheTtlSeconds, evaluateDbFreshness } from "../src/compliance.js";
import { MAX_CACHE_TTL_SECONDS, STALE_DB_AGE_SECONDS } from "../src/constants.js";
import { buildRfcSpecialRecord, parseIpLiteral } from "../src/ip.js";

describe("parseIpLiteral — strict IPv4/IPv6 validation & zero-SSRF", () => {
  it("parses and canonicalizes valid public IPv4 and IPv6 addresses", () => {
    const v4 = parseIpLiteral("8.8.8.8");
    expect(v4).toMatchObject({
      version: 4,
      canonical: "8.8.8.8",
      isPrivate: false,
      scope: "public",
      cacheKey: "8.8.8.8",
      rateLimitKey: "8.8.8.8",
      ipv4Int: 0x08080808,
    });

    const v6 = parseIpLiteral("2001:4860:4860:0000:0000:0000:0000:8888");
    expect(v6).toMatchObject({
      version: 6,
      canonical: "2001:4860:4860::8888",
      isPrivate: false,
      scope: "public",
      cacheKey: "2001:4860:4860::/64",
      rateLimitKey: "2001:4860:4860::/64",
      prefix64: "2001:4860:4860::/64",
      ipv6Words: [0x20014860, 0x48600000, 0x00000000, 0x00008888],
    });

    // RFC 5952: do not compress a single 16-bit zero group
    const v6SingleZero = parseIpLiteral("2001:db9:0:1:2:3:4:5");
    expect(v6SingleZero?.canonical).toBe("2001:db9:0:1:2:3:4:5");
    expect(v6SingleZero?.cacheKey).toBe("2001:db9:0:1::/64");
  });

  it("unmaps ::ffff: IPv4-mapped IPv6 addresses to canonical IPv4", () => {
    const mappedPublic = parseIpLiteral("::ffff:8.8.8.8");
    expect(mappedPublic?.version).toBe(4);
    expect(mappedPublic?.canonical).toBe("8.8.8.8");
    expect(mappedPublic?.isPrivate).toBe(false);

    const mappedHex = parseIpLiteral("0:0:0:0:0:ffff:0a00:0001");
    expect(mappedHex?.version).toBe(4);
    expect(mappedHex?.canonical).toBe("10.0.0.1");
    expect(mappedHex?.isPrivate).toBe(true);
    expect(mappedHex?.scope).toBe("private");
  });

  it("rejects hostnames, URLs, ports, CIDRs, octal/hex forms, brackets, and zone IDs", () => {
    const invalidInputs = [
      "",
      "   ",
      "example.com",
      "localhost",
      "http://8.8.8.8",
      "https://1.1.1.1/api",
      "8.8.8.8:53",
      "8.8.8.8/24",
      "2001:4860:4860::8888/64",
      "[::1]",
      "[2001:4860:4860::8888]",
      "fe80::1%eth0",
      "0177.0.0.1",
      "010.0.0.1",
      "0x7f000001",
      "2130706433",
      "256.1.1.1",
      "1.2.3",
      "1.2.3.4.5",
      "1::2::3",
      ":1",
      "1:",
      "1:2:3:4:5:6:7::8",
      "1:2:3:4:5:6:7:8:9",
      "::ffff:999.1.1.1",
      "8.8.8.8\n1.1.1.1",
    ];
    for (const bad of invalidInputs) {
      expect(parseIpLiteral(bad), `expected ${JSON.stringify(bad)} to be rejected`).toBeNull();
    }
  });

  it("classifies all non-public IPv4 and IPv6 ranges accurately", () => {
    const cases: Array<[string, string, string]> = [
      ["0.0.0.0", "0.0.0.0", "unspecified"],
      ["0.1.2.3", "0.1.2.3", "reserved"],
      ["10.0.0.1", "10.0.0.1", "private"],
      ["172.16.0.1", "172.16.0.1", "private"],
      ["172.31.255.254", "172.31.255.254", "private"],
      ["192.168.1.1", "192.168.1.1", "private"],
      ["100.64.0.1", "100.64.0.1", "cgnat"],
      ["100.127.255.254", "100.127.255.254", "cgnat"],
      ["127.0.0.1", "127.0.0.1", "loopback"],
      ["169.254.169.254", "169.254.169.254", "link_local"],
      ["192.0.0.1", "192.0.0.1", "reserved"],
      ["192.0.2.1", "192.0.2.1", "documentation"],
      ["198.51.100.42", "198.51.100.42", "documentation"],
      ["203.0.113.7", "203.0.113.7", "documentation"],
      ["198.18.0.1", "198.18.0.1", "benchmarking"],
      ["198.19.255.254", "198.19.255.254", "benchmarking"],
      ["224.0.0.251", "224.0.0.251", "link_local"],
      ["239.0.0.1", "239.0.0.1", "multicast"],
      ["240.0.0.1", "240.0.0.1", "reserved"],
      ["255.255.255.255", "255.255.255.255", "broadcast"],
      ["::", "::", "unspecified"],
      ["::1", "::1", "loopback"],
      ["fc00::1", "fc00::1", "private"],
      ["fd12:3456:789a::1", "fd12:3456:789a::1", "private"],
      ["fe80::1", "fe80::1", "link_local"],
      ["ff02::1", "ff02::1", "link_local"],
      ["ff0e::1", "ff0e::1", "multicast"],
      ["2001:db8::1", "2001:db8::1", "documentation"],
      ["3fff::1", "3fff::1", "documentation"],
      ["2001:2::1", "2001:2::1", "benchmarking"],
      ["100::1", "100::1", "discard"],
      ["64:ff9b::1", "64:ff9b::1", "reserved"],
    ];

    for (const [input, wantCanonical, wantScope] of cases) {
      const parsed = parseIpLiteral(input);
      expect(parsed, `failed to parse ${input}`).not.toBeNull();
      expect(parsed!.canonical).toBe(wantCanonical);
      expect(parsed!.isPrivate).toBe(true);
      expect(parsed!.scope).toBe(wantScope);

      const rec = buildRfcSpecialRecord(parsed!);
      expect(rec.source).toBe("rfc_special");
      expect(rec.is_private).toBe(true);
      expect(rec.ip_scope).toBe(wantScope);
      expect(rec.attribution).toContain("MaxMind");
    }
  });

  it("clamps cache TTL to <= 24h and detects db_epoch > 29 days", () => {
    expect(resolveCacheTtlSeconds("999999")).toBe(MAX_CACHE_TTL_SECONDS);
    expect(resolveCacheTtlSeconds("3600")).toBe(3600);
    expect(resolveCacheTtlSeconds("")).toBe(21_600);

    const now = 1_767_225_600; // 2026-01-01T00:00:00Z
    expect(evaluateDbFreshness(now - 86_400, now).stale).toBe(false);
    expect(evaluateDbFreshness(now - STALE_DB_AGE_SECONDS, now).stale).toBe(false);
    expect(evaluateDbFreshness(now - STALE_DB_AGE_SECONDS - 1, now).stale).toBe(true);
  });
});
