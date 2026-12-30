#!/usr/bin/env bash
# Update GeoIP upstream databases into GEOIP_DIR using a freshest-wins strategy:
#
#   1. MaxMind GeoLite2 (City / Country / ASN):
#      - Runs ALL configured sources (official MaxMind via geoipupdate AND any
#        configured open-source GitHub mirrors in MMDB_MIRROR_BASES / MMDB_*_URLS)
#        into isolated candidate directories with per-source ETag caching.
#      - Calls `geoip-publisher --select-best` to validate every candidate MMDB
#        and atomically install the freshest valid build_epoch into GEOIP_DIR
#        (tie-break prefers official MaxMind over mirrors; corrupt or stale
#        mirrors never overwrite a fresher database).
#   2. ip2region v4/v6 XDB (CN supplement; set ENABLE_IP2REGION=false to skip):
#      - Uses IP2REGION_BASES / IP2REGION_BASE (comma- or newline-separated
#        fallback list; defaults to lionsoul2014/ip2region master).
set -euo pipefail

GEOIP_CONF="${GEOIP_CONF:-/etc/geoip/GeoIP.conf}"
GEOIP_DIR="${GEOIP_DIR:-/var/lib/geoip}"
ETAG_DIR="${GEOIP_DIR}/.etags"
CANDIDATE_CACHE_DIR="${GEOIP_DIR}/.candidates"
GEOIP_PUBLISHER_BIN="${GEOIP_PUBLISHER_BIN:-$(command -v geoip-publisher 2>/dev/null || true)}"

MMDB_MIRROR_BASES="${MMDB_MIRROR_BASES:-${MMDB_MIRROR_BASE:-}}"
MMDB_CITY_URLS="${MMDB_CITY_URLS:-${MMDB_CITY_URL:-}}"
MMDB_COUNTRY_URLS="${MMDB_COUNTRY_URLS:-${MMDB_COUNTRY_URL:-}}"
MMDB_ASN_URLS="${MMDB_ASN_URLS:-${MMDB_ASN_URL:-}}"

ENABLE_IP2REGION="${ENABLE_IP2REGION:-true}"
IP2REGION_BASES="${IP2REGION_BASES:-${IP2REGION_BASE:-https://raw.githubusercontent.com/lionsoul2014/ip2region/master/data}}"

mkdir -p "$GEOIP_DIR" "$ETAG_DIR" "$CANDIDATE_CACHE_DIR"

TMP_CONF=""
cleanup() {
  if [[ -n "$TMP_CONF" ]]; then
    rm -f "$TMP_CONF"
  fi
}
trap cleanup EXIT

split_list() {
  local raw="$1"
  printf '%s\n' "$raw" | tr ',' '\n' | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e '/^$/d'
}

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

  mkdir -p "$(dirname "$dest")"
  local curl_args=(-fsSL --max-time 180 --etag-save "$etag_tmp" -o "$tmp")
  if [[ -f "$dest" && -f "$etag" ]]; then
    curl_args+=(--etag-compare "$etag")
  fi

  if curl "${curl_args[@]}" "$url"; then
    if [[ -s "$tmp" ]]; then
      chmod 0644 "$tmp"
      mv -f "$tmp" "$dest"
      mv -f "$etag_tmp" "$etag"
      echo "fetched ${name} from ${url}"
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

have_official=false
if [[ -n "${MAXMIND_ACCOUNT_ID:-}" && -n "${MAXMIND_LICENSE_KEY:-}" ]] || [[ -r "$GEOIP_CONF" ]]; then
  have_official=true
fi
have_mirrors=false
if [[ -n "$MMDB_MIRROR_BASES" || -n "$MMDB_CITY_URLS" || -n "$MMDB_COUNTRY_URLS" || -n "$MMDB_ASN_URLS" ]]; then
  have_mirrors=true
fi

if [[ "$have_official" == "false" && "$have_mirrors" == "false" ]]; then
  echo "error: configure MaxMind credentials (GEOIP_CONF or MAXMIND_ACCOUNT_ID+MAXMIND_LICENSE_KEY) and/or MMDB_MIRROR_BASES/MMDB_*_URLS" >&2
  exit 1
fi

mmdb_ok=false

# 1a. Official MaxMind GeoLite2 (priority 00-maxmind).
if [[ "$have_official" == "true" ]]; then
  mm_dir="${CANDIDATE_CACHE_DIR}/00-maxmind"
  mkdir -p "$mm_dir"
  if [[ -n "${MAXMIND_ACCOUNT_ID:-}" && -n "${MAXMIND_LICENSE_KEY:-}" ]]; then
    TMP_CONF="$(mktemp)"
    chmod 0600 "$TMP_CONF"
    cat > "$TMP_CONF" <<EOF
AccountID ${MAXMIND_ACCOUNT_ID}
LicenseKey ${MAXMIND_LICENSE_KEY}
EditionIDs ${MAXMIND_EDITION_IDS:-GeoLite2-City GeoLite2-Country GeoLite2-ASN}
DatabaseDirectory ${mm_dir}
EOF
    if geoipupdate -f "$TMP_CONF" -d "$mm_dir" -o; then
      mmdb_ok=true
    else
      echo "warning: official geoipupdate failed; continuing with mirrors if configured" >&2
    fi
  else
    if geoipupdate -f "$GEOIP_CONF" -d "$mm_dir" -o; then
      mmdb_ok=true
    else
      echo "warning: official geoipupdate failed; continuing with mirrors if configured" >&2
    fi
  fi
fi

# 1b. Open-source GitHub mirrors (each mirror into its own candidate dir so freshest build_epoch wins).
idx=1
if [[ -n "$MMDB_MIRROR_BASES" ]]; then
  while IFS= read -r base; do
    mdir="${CANDIDATE_CACHE_DIR}/$(printf '%02d-mirror-%s' "$idx" "$(url_key "$base")")"
    for f in GeoLite2-City.mmdb GeoLite2-Country.mmdb GeoLite2-ASN.mmdb; do
      if fetch_one_url "${base%/}/${f}" "${mdir}/${f}"; then
        mmdb_ok=true
      fi
    done
    idx=$((idx + 1))
  done < <(split_list "$MMDB_MIRROR_BASES")
fi

# 1c. Optional per-file explicit mirror URLs.
fetch_explicit_list() {
  local raw="$1"
  local filename="$2"
  [[ -z "$raw" ]] && return 0
  while IFS= read -r url; do
    local mdir="${CANDIDATE_CACHE_DIR}/$(printf '%02d-url-%s' "$idx" "$(url_key "$url")")"
    if fetch_one_url "$url" "${mdir}/${filename}"; then
      mmdb_ok=true
    fi
    idx=$((idx + 1))
  done < <(split_list "$raw")
}
fetch_explicit_list "$MMDB_CITY_URLS" "GeoLite2-City.mmdb"
fetch_explicit_list "$MMDB_COUNTRY_URLS" "GeoLite2-Country.mmdb"
fetch_explicit_list "$MMDB_ASN_URLS" "GeoLite2-ASN.mmdb"

if [[ "$mmdb_ok" == "false" && ! -f "${GEOIP_DIR}/GeoLite2-City.mmdb" ]]; then
  echo "error: all MMDB sources failed and no existing GeoLite2-City.mmdb is present" >&2
  exit 1
fi

# 2. ip2region CN supplement (multi-mirror fallback into candidate dirs).
enable_ip2region_lc="$(printf '%s' "$ENABLE_IP2REGION" | tr '[:upper:]' '[:lower:]')"
if [[ "$enable_ip2region_lc" != "false" && "$enable_ip2region_lc" != "0" ]]; then
  xidx=1
  while IFS= read -r base; do
    xdir="${CANDIDATE_CACHE_DIR}/$(printf '%02d-ip2region-%s' "$xidx" "$(url_key "$base")")"
    for f in ip2region_v4.xdb ip2region_v6.xdb; do
      fetch_one_url "${base%/}/${f}" "${xdir}/${f}" || true
    done
    xidx=$((xidx + 1))
  done < <(split_list "$IP2REGION_BASES")
fi

# 3. Validate all candidates and install the freshest valid build_epoch into GEOIP_DIR.
if [[ -n "$GEOIP_PUBLISHER_BIN" && -x "$GEOIP_PUBLISHER_BIN" ]]; then
  "$GEOIP_PUBLISHER_BIN" --select-best "$CANDIDATE_CACHE_DIR" --data-dir "$GEOIP_DIR"
else
  # Fallback when running standalone without geoip-publisher binary: first non-empty candidate per file.
  for f in GeoLite2-City.mmdb GeoLite2-Country.mmdb GeoLite2-ASN.mmdb ip2region_v4.xdb ip2region_v6.xdb; do
    for cand in "$CANDIDATE_CACHE_DIR"/*/"$f"; do
      if [[ -s "$cand" ]]; then
        cp -f "$cand" "${GEOIP_DIR}/${f}.tmp.$$"
        chmod 0644 "${GEOIP_DIR}/${f}.tmp.$$"
        mv -f "${GEOIP_DIR}/${f}.tmp.$$" "${GEOIP_DIR}/${f}"
        break
      fi
    done
  done
fi

chmod 0755 "$GEOIP_DIR"
chmod 0644 "$GEOIP_DIR"/*.mmdb "$GEOIP_DIR"/*.xdb 2>/dev/null || true
