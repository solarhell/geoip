#!/usr/bin/env bash
# Update GeoIP upstream databases into GEOIP_DIR.
#
# Supports official MaxMind credentials AND multi-mirror open-source GitHub URLs:
#   1. MaxMind GeoLite2 (City / Country / ASN):
#      - Official mode (when GEOIP_CONF is readable, or MAXMIND_ACCOUNT_ID +
#        MAXMIND_LICENSE_KEY are set): uses `geoipupdate` with atomic replacement.
#      - Open mirror mode (when MMDB_MIRROR_BASES / MMDB_MIRROR_BASE or per-file
#        MMDB_*_URLS / MMDB_*_URL is set): tries URLs in order with per-URL ETag
#        caching and atomic rename; first healthy mirror wins.
#        Example:
#          MMDB_MIRROR_BASES="https://mirror-a.example/download,https://mirror-b.example/download"
#   2. ip2region v4/v6 XDB (CN supplement; set ENABLE_IP2REGION=false to skip):
#      - Uses IP2REGION_BASES / IP2REGION_BASE (comma- or newline-separated fallback list;
#        defaults to https://raw.githubusercontent.com/lionsoul2014/ip2region/master/data).
#      - Failure across all mirrors warns and preserves existing local file.
set -euo pipefail

GEOIP_CONF="${GEOIP_CONF:-/etc/geoip/GeoIP.conf}"
GEOIP_DIR="${GEOIP_DIR:-/var/lib/geoip}"
ETAG_DIR="${GEOIP_DIR}/.etags"

MMDB_MIRROR_BASES="${MMDB_MIRROR_BASES:-${MMDB_MIRROR_BASE:-}}"
MMDB_CITY_URLS="${MMDB_CITY_URLS:-${MMDB_CITY_URL:-}}"
MMDB_COUNTRY_URLS="${MMDB_COUNTRY_URLS:-${MMDB_COUNTRY_URL:-}}"
MMDB_ASN_URLS="${MMDB_ASN_URLS:-${MMDB_ASN_URL:-}}"

ENABLE_IP2REGION="${ENABLE_IP2REGION:-true}"
IP2REGION_BASES="${IP2REGION_BASES:-${IP2REGION_BASE:-https://raw.githubusercontent.com/lionsoul2014/ip2region/master/data}}"

mkdir -p "$GEOIP_DIR" "$ETAG_DIR"

TMP_CONF=""
cleanup() {
  if [[ -n "$TMP_CONF" ]]; then
    rm -f "$TMP_CONF"
  fi
}
trap cleanup EXIT

# Split comma- or newline-separated URL list into trimmed non-empty lines.
split_list() {
  local raw="$1"
  printf '%s\n' "$raw" | tr ',' '\n' | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e '/^$/d'
}

# Build candidate URL list for a file from explicit per-file URLs + base mirrors.
build_candidates() {
  local explicit="$1"
  local bases="$2"
  local filename="$3"
  if [[ -n "$explicit" ]]; then
    split_list "$explicit"
  fi
  if [[ -n "$bases" ]]; then
    while IFS= read -r base; do
      printf '%s/%s\n' "${base%/}" "$filename"
    done < <(split_list "$bases")
  fi
}

# Hash URL so each mirror keeps its own ETag file (never cross-send ETags between mirrors).
url_key() {
  local url="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    printf '%s' "$url" | sha256sum | cut -c1-16
  elif command -v shasum >/dev/null 2>&1; then
    printf '%s' "$url" | shasum -a 256 | cut -c1-16
  else
    printf '%s' "$url" | cksum | awk '{print $1}'
  fi
}

fetch_one_url() {
  local url="$1"
  local dest="$2"
  local name
  name="$(basename "$dest")"
  local etag="${ETAG_DIR}/${name}.$(url_key "$url").etag"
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
      echo "updated ${name} from ${url}"
    else
      rm -f "$tmp" "$etag_tmp"
      echo "unchanged ${name} (${url})"
    fi
    return 0
  fi

  rm -f "$tmp" "$etag_tmp"
  echo "warning: mirror failed for ${name}: ${url}" >&2
  return 1
}

fetch_from_mirrors() {
  local dest="$1"
  local fatal="$2"
  shift 2
  local name
  name="$(basename "$dest")"
  local tried=0

  local url
  for url in "$@"; do
    [[ -z "$url" ]] && continue
    tried=$((tried + 1))
    if fetch_one_url "$url" "$dest"; then
      return 0
    fi
  done

  if [[ "$tried" -eq 0 ]]; then
    return 0
  fi
  if [[ "$fatal" == "true" ]]; then
    echo "error: all ${tried} mirror(s) failed for ${name}" >&2
    return 1
  fi
  echo "warning: all ${tried} mirror(s) failed for ${name}; keeping existing ${dest}" >&2
  return 0
}

# 1. MaxMind GeoLite2 (official geoipupdate OR multi-mirror open URLs).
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
elif [[ -n "$MMDB_MIRROR_BASES" || -n "$MMDB_CITY_URLS" ]]; then
  city_urls=()
  while IFS= read -r u; do city_urls+=("$u"); done < <(build_candidates "$MMDB_CITY_URLS" "$MMDB_MIRROR_BASES" "GeoLite2-City.mmdb")
  country_urls=()
  while IFS= read -r u; do country_urls+=("$u"); done < <(build_candidates "$MMDB_COUNTRY_URLS" "$MMDB_MIRROR_BASES" "GeoLite2-Country.mmdb")
  asn_urls=()
  while IFS= read -r u; do asn_urls+=("$u"); done < <(build_candidates "$MMDB_ASN_URLS" "$MMDB_MIRROR_BASES" "GeoLite2-ASN.mmdb")

  fetch_from_mirrors "${GEOIP_DIR}/GeoLite2-City.mmdb" "true" "${city_urls[@]}"
  if [[ "${#country_urls[@]}" -gt 0 ]]; then
    fetch_from_mirrors "${GEOIP_DIR}/GeoLite2-Country.mmdb" "false" "${country_urls[@]}"
  fi
  if [[ "${#asn_urls[@]}" -gt 0 ]]; then
    fetch_from_mirrors "${GEOIP_DIR}/GeoLite2-ASN.mmdb" "false" "${asn_urls[@]}"
  fi
else
  echo "error: configure MaxMind credentials (GEOIP_CONF or MAXMIND_ACCOUNT_ID+MAXMIND_LICENSE_KEY) or set MMDB_MIRROR_BASES/MMDB_CITY_URLS" >&2
  exit 1
fi

# 2. ip2region CN supplement (multi-mirror ETag-conditional; failure keeps previous file).
enable_ip2region_lc="$(printf '%s' "$ENABLE_IP2REGION" | tr '[:upper:]' '[:lower:]')"
if [[ "$enable_ip2region_lc" != "false" && "$enable_ip2region_lc" != "0" ]]; then
  for f in ip2region_v4.xdb ip2region_v6.xdb; do
    xdb_urls=()
    while IFS= read -r u; do xdb_urls+=("$u"); done < <(build_candidates "" "$IP2REGION_BASES" "$f")
    fetch_from_mirrors "${GEOIP_DIR}/${f}" "false" "${xdb_urls[@]}"
  done
fi

chmod 0755 "$GEOIP_DIR"
chmod 0644 "$GEOIP_DIR"/*.mmdb "$GEOIP_DIR"/*.xdb 2>/dev/null || true
