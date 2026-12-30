#!/usr/bin/env bash
# Update GeoIP upstream databases into GEOIP_DIR.
#
# Supports both official MaxMind credentials and open-source GitHub mirror URLs:
#   1. MaxMind GeoLite2 (City / Country / ASN):
#      - Official mode (default when GEOIP_CONF is readable, or MAXMIND_ACCOUNT_ID +
#        MAXMIND_LICENSE_KEY are set): uses `geoipupdate` with atomic replacement.
#      - Open mirror mode (when MMDB_MIRROR_BASE or MMDB_CITY_URL is set): downloads
#        .mmdb files directly via curl with ETag caching and atomic rename.
#        Example: MMDB_MIRROR_BASE="https://github.com/P3TERX/GeoLite.mmdb/releases/latest/download"
#   2. ip2region v4/v6 XDB (CN supplement; set ENABLE_IP2REGION=false to skip):
#      - Defaults to https://raw.githubusercontent.com/lionsoul2014/ip2region/master/data
#      - ETag-conditional; fetch failure warns and preserves existing local file.
set -euo pipefail

GEOIP_CONF="${GEOIP_CONF:-/etc/geoip/GeoIP.conf}"
GEOIP_DIR="${GEOIP_DIR:-/var/lib/geoip}"
ETAG_DIR="${GEOIP_DIR}/.etags"

MMDB_MIRROR_BASE="${MMDB_MIRROR_BASE:-}"
MMDB_CITY_URL="${MMDB_CITY_URL:-}"
MMDB_COUNTRY_URL="${MMDB_COUNTRY_URL:-}"
MMDB_ASN_URL="${MMDB_ASN_URL:-}"

ENABLE_IP2REGION="${ENABLE_IP2REGION:-true}"
IP2REGION_BASE="${IP2REGION_BASE:-https://raw.githubusercontent.com/lionsoul2014/ip2region/master/data}"

mkdir -p "$GEOIP_DIR" "$ETAG_DIR"

TMP_CONF=""
cleanup() {
  if [[ -n "$TMP_CONF" ]]; then
    rm -f "$TMP_CONF"
  fi
}
trap cleanup EXIT

fetch_with_etag() {
  local url="$1"
  local dest="$2"
  local fatal="$3"
  local name
  name="$(basename "$dest")"
  local etag="${ETAG_DIR}/${name}.etag"
  local etag_tmp="${etag}.tmp.$$"
  local tmp="${dest}.tmp.$$"

  local curl_args=(-fsSL --max-time 180 --etag-save "$etag_tmp" -o "$tmp")
  if [[ -f "$dest" && -f "$etag" ]]; then
    curl_args+=(--etag-compare "$etag")
  fi

  if curl "${curl_args[@]}" "$url"; then
    if [[ -s "$tmp" ]]; then
      chmod 0644 "$tmp"
      mv -f "$tmp" "$dest"
      mv -f "$etag_tmp" "$etag"
      echo "updated ${name}"
    else
      rm -f "$tmp" "$etag_tmp"
      echo "unchanged ${name}"
    fi
  else
    rm -f "$tmp" "$etag_tmp"
    if [[ "$fatal" == "true" ]]; then
      echo "error: failed to fetch ${url}" >&2
      return 1
    fi
    echo "warning: failed to fetch ${url}; keeping existing ${dest}" >&2
  fi
}

# 1. MaxMind GeoLite2 (official geoipupdate OR configured open mirror URLs).
if [[ -n "${MAXMIND_ACCOUNT_ID:-}" && -n "${MAXMIND_LICENSE_KEY:-}" ]]; then
  TMP_CONF="$(mktemp)"
  chmod 0600 "$TMP_CONF"
  cat > "$TMP_CONF" <<EOF
AccountID ${MAXMIND_ACCOUNT_ID}
LicenseKey ${MAXMIND_LICENSE_KEY}
EditionIDs ${MAXMIND_EDITION_IDS:-GeoLite2-City GeoLite2-Country GeoLite2-ASN}
DatabaseDirectory ${GEOIP_DIR}
EOF
  geoipupdate -f "$TMP_CONF" -d "$GEOIP_DIR" -o
elif [[ -r "$GEOIP_CONF" ]]; then
  geoipupdate -f "$GEOIP_CONF" -d "$GEOIP_DIR" -o
elif [[ -n "$MMDB_MIRROR_BASE" || -n "$MMDB_CITY_URL" ]]; then
  base="${MMDB_MIRROR_BASE%/}"
  city_url="${MMDB_CITY_URL:-${base}/GeoLite2-City.mmdb}"
  country_url="${MMDB_COUNTRY_URL:-${base:+${base}/GeoLite2-Country.mmdb}}"
  asn_url="${MMDB_ASN_URL:-${base:+${base}/GeoLite2-ASN.mmdb}}"

  fetch_with_etag "$city_url" "${GEOIP_DIR}/GeoLite2-City.mmdb" "true"
  if [[ -n "$country_url" ]]; then
    fetch_with_etag "$country_url" "${GEOIP_DIR}/GeoLite2-Country.mmdb" "false"
  fi
  if [[ -n "$asn_url" ]]; then
    fetch_with_etag "$asn_url" "${GEOIP_DIR}/GeoLite2-ASN.mmdb" "false"
  fi
else
  echo "error: configure MaxMind credentials (GEOIP_CONF or MAXMIND_ACCOUNT_ID+MAXMIND_LICENSE_KEY) or set MMDB_MIRROR_BASE/MMDB_CITY_URL" >&2
  exit 1
fi

# 2. ip2region CN supplement (ETag-conditional; failure keeps previous file).
if [[ "${ENABLE_IP2REGION,,}" != "false" && "${ENABLE_IP2REGION}" != "0" ]]; then
  for f in ip2region_v4.xdb ip2region_v6.xdb; do
    fetch_with_etag "${IP2REGION_BASE%/}/${f}" "${GEOIP_DIR}/${f}" "false"
  done
fi

chmod 0755 "$GEOIP_DIR"
chmod 0644 "$GEOIP_DIR"/*.mmdb "$GEOIP_DIR"/*.xdb 2>/dev/null || true
