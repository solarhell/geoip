//! Lightweight async Connect JSON over UDS/HTTP client for `geoipd`
//! (`/geoip.v1.GeoIPService/Lookup`, `/healthz`, `/status`).
//!
//! Enforces `X-GeoIP-Caller` and `X-GeoIP-Purpose` observability headers,
//! includes a concurrency-safe bounded TTL cache, and supports both Unix
//! Domain Sockets and plain HTTP endpoints without heavy HTTP client stacks.

use std::collections::HashMap;
use std::fmt;
use std::net::IpAddr;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use serde_json::Value;
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};
use tokio::net::TcpStream;

/// Default local Unix Domain Socket for `geoipd`.
pub const DEFAULT_ENDPOINT: &str = "unix:///run/geoip/geoipd.sock";
/// Default per-request timeout (300ms) to keep caller paths low-latency.
pub const DEFAULT_TIMEOUT: Duration = Duration::from_millis(300);
/// Default maximum cached IP entries.
pub const DEFAULT_CACHE_SIZE: usize = 4096;
/// Default cache TTL for positive responses.
pub const DEFAULT_CACHE_TTL: Duration = Duration::from_secs(300);
/// Default shorter cache TTL for HTTP 404 / empty responses.
pub const DEFAULT_NOT_FOUND_CACHE_TTL: Duration = Duration::from_secs(60);
/// Default minimum interval between rate-limited error logs.
pub const DEFAULT_ERROR_LOG_INTERVAL: Duration = Duration::from_secs(60);

/// HTTP header identifying the calling service.
pub const HEADER_CALLER: &str = "X-GeoIP-Caller";
/// HTTP header identifying the bounded low-cardinality purpose.
pub const HEADER_PURPOSE: &str = "X-GeoIP-Purpose";

const LOOKUP_PATH: &str = "/geoip.v1.GeoIPService/Lookup";
const MAX_LABEL_LEN: usize = 32;
const MAX_RESPONSE_BYTES: usize = 256 * 1024;

/// Client error type.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Error {
    InvalidConfig(String),
    InvalidIp(String),
    Transport(String),
    Timeout(Duration),
    HttpStatus(u16),
    NotFound,
    Decode(String),
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::InvalidConfig(msg) => write!(f, "invalid geoip client config: {msg}"),
            Self::InvalidIp(msg) => write!(f, "invalid ip: {msg}"),
            Self::Transport(msg) => write!(f, "geoipd transport error: {msg}"),
            Self::Timeout(d) => write!(f, "geoipd request timed out after {}ms", d.as_millis()),
            Self::HttpStatus(code) => write!(f, "geoipd returned HTTP {code}"),
            Self::NotFound => write!(f, "geoipd record not found"),
            Self::Decode(msg) => write!(f, "geoipd decode error: {msg}"),
        }
    }
}

impl std::error::Error for Error {}

/// Configuration for [`Client`].
#[derive(Debug, Clone)]
pub struct Config {
    /// Endpoint (`unix:///path/to.sock`, `unix:/path/to.sock`, or `http://host:port`).
    pub endpoint: String,
    /// Calling service name (required; must match `[a-z0-9_-]{1,32}` after trim/lowercase).
    pub caller: String,
    /// Bounded use-case tag (required; must match `[a-z0-9_-]{1,32}` after trim/lowercase).
    pub purpose: String,
    /// Per-request timeout (zero uses [`DEFAULT_TIMEOUT`]).
    pub timeout: Duration,
    /// Maximum cached entries (`None` uses [`DEFAULT_CACHE_SIZE`]; `Some(0)` disables cache).
    pub cache_size: Option<usize>,
    /// Positive cache TTL (zero uses [`DEFAULT_CACHE_TTL`]).
    pub cache_ttl: Duration,
    /// Negative cache TTL for 404/not-found (`None` uses [`DEFAULT_NOT_FOUND_CACHE_TTL`]; `Some(Duration::ZERO)` disables).
    pub not_found_cache_ttl: Option<Duration>,
}

impl Config {
    /// Creates a config with sensible defaults and mandatory caller/purpose.
    pub fn new(
        endpoint: impl Into<String>,
        caller: impl Into<String>,
        purpose: impl Into<String>,
    ) -> Self {
        Self {
            endpoint: endpoint.into(),
            caller: caller.into(),
            purpose: purpose.into(),
            timeout: DEFAULT_TIMEOUT,
            cache_size: Some(DEFAULT_CACHE_SIZE),
            cache_ttl: DEFAULT_CACHE_TTL,
            not_found_cache_ttl: Some(DEFAULT_NOT_FOUND_CACHE_TTL),
        }
    }
}

/// Resolved geographic and network metadata returned by `geoipd`.
#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub struct Resolved {
    pub ip: String,
    pub country: String,
    pub country_name: String,
    pub region: String,
    pub region_name: String,
    pub city: String,
    pub city_name_zh: String,
    pub subdivision_code: String,
    pub timezone: String,
    pub asn: i64,
    pub asn_org: String,
    pub isp: String,
    pub source: String,
    pub is_private: bool,
    pub ip_scope: String,
}

/// Loaded source metadata returned by `geoipd /status`.
#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub struct SourceStatus {
    pub name: String,
    pub format: String,
    pub edition: String,
    pub build_epoch: i64,
    pub loaded: bool,
}

/// Subset of `geoipd /status`.
#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub struct StatusResponse {
    pub service: String,
    pub version: String,
    pub sources: Vec<SourceStatus>,
    pub queries_total: u64,
    pub errors_total: u64,
}

#[derive(Debug, Clone)]
enum Endpoint {
    #[cfg(unix)]
    Unix { path: String, display: String },
    Http {
        host_port: String,
        host_header: String,
        base_path: String,
        display: String,
    },
}

impl Endpoint {
    fn parse(raw: &str) -> Result<Self, Error> {
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            return Err(Error::InvalidConfig("endpoint is required".to_string()));
        }
        if let Some(rest) = trimmed
            .strip_prefix("unix://")
            .or_else(|| trimmed.strip_prefix("unix:"))
        {
            let path = rest.trim();
            if path.is_empty() {
                return Err(Error::InvalidConfig("unix endpoint missing socket path".to_string()));
            }
            #[cfg(unix)]
            {
                return Ok(Self::Unix {
                    path: path.to_string(),
                    display: format!("unix://{path}"),
                });
            }
            #[cfg(not(unix))]
            {
                return Err(Error::InvalidConfig(
                    "unix domain sockets are not supported on this platform".to_string(),
                ));
            }
        }
        if let Some(rest) = trimmed.strip_prefix("http://") {
            if rest.contains('@') {
                return Err(Error::InvalidConfig(
                    "endpoint must not contain userinfo credentials".to_string(),
                ));
            }
            if rest.contains('?') || rest.contains('#') {
                return Err(Error::InvalidConfig(
                    "endpoint must not contain query or fragment".to_string(),
                ));
            }
            let (authority, path_part) = match rest.find('/') {
                Some(idx) => (&rest[..idx], &rest[idx..]),
                None => (rest, ""),
            };
            if authority.is_empty() {
                return Err(Error::InvalidConfig("http endpoint missing host".to_string()));
            }
            let host_port = if has_explicit_port(authority) {
                authority.to_string()
            } else {
                format!("{authority}:80")
            };
            let base_path = path_part.trim_end_matches('/').to_string();
            let display = format!("http://{authority}{base_path}");
            return Ok(Self::Http {
                host_port,
                host_header: authority.to_string(),
                base_path,
                display,
            });
        }
        Err(Error::InvalidConfig(
            "unsupported endpoint (only unix:// or http:// supported)".to_string(),
        ))
    }

    fn display(&self) -> &str {
        match self {
            #[cfg(unix)]
            Self::Unix { display, .. } => display,
            Self::Http { display, .. } => display,
        }
    }
}

fn has_explicit_port(authority: &str) -> bool {
    if let Some(rest) = authority.strip_prefix('[') {
        rest.contains("]:")
    } else {
        authority.contains(':')
    }
}

struct CacheEntry {
    value: Option<Resolved>,
    expires_at: Instant,
    last_used: u64,
}

struct SharedCache {
    max_items: usize,
    ttl: Duration,
    not_found_ttl: Duration,
    state: Mutex<CacheState>,
}

struct CacheState {
    tick: u64,
    items: HashMap<String, CacheEntry>,
}

impl SharedCache {
    fn new(max_items: usize, ttl: Duration, not_found_ttl: Duration) -> Self {
        Self {
            max_items,
            ttl,
            not_found_ttl,
            state: Mutex::new(CacheState {
                tick: 0,
                items: HashMap::new(),
            }),
        }
    }

    fn get(&self, key: &str) -> Option<Option<Resolved>> {
        let mut guard = self.state.lock().ok()?;
        let now = Instant::now();
        let expired = guard.items.get(key).is_some_and(|e| now >= e.expires_at);
        if expired {
            guard.items.remove(key);
            return None;
        }
        guard.tick = guard.tick.wrapping_add(1);
        let tick = guard.tick;
        let entry = guard.items.get_mut(key)?;
        entry.last_used = tick;
        Some(entry.value.clone())
    }

    fn set(&self, key: String, value: Option<Resolved>) {
        let ttl = if value.is_some() {
            self.ttl
        } else {
            if self.not_found_ttl.is_zero() {
                return;
            }
            self.not_found_ttl
        };
        let Ok(mut guard) = self.state.lock() else {
            return;
        };
        let now = Instant::now();
        guard.tick = guard.tick.wrapping_add(1);
        let tick = guard.tick;
        if !guard.items.contains_key(&key) && guard.items.len() >= self.max_items {
            guard.items.retain(|_, v| now < v.expires_at);
            if guard.items.len() >= self.max_items
                && let Some(evict_key) = guard
                    .items
                    .iter()
                    .min_by_key(|(_, v)| v.last_used)
                    .map(|(k, _)| k.clone())
            {
                guard.items.remove(&evict_key);
            }
        }
        guard.items.insert(
            key,
            CacheEntry {
                value,
                expires_at: now + ttl,
                last_used: tick,
            },
        );
    }
}

/// Concurrency-safe, cloneable async `geoipd` client.
///
/// Cloning shares the internal cache. Use [`Client::with_purpose`] to derive a
/// view with a different `X-GeoIP-Purpose` header.
#[derive(Clone)]
pub struct Client {
    endpoint: Endpoint,
    caller: String,
    purpose: String,
    timeout: Duration,
    cache: Option<Arc<SharedCache>>,
}

/// Trims and lowercases a caller or purpose label and validates `[a-z0-9_-]{1,32}`.
pub fn normalize_label(raw: &str) -> Option<String> {
    let s = raw.trim().to_ascii_lowercase();
    if s.is_empty() || s.len() > MAX_LABEL_LEN {
        return None;
    }
    if s.bytes()
        .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-' || b == b'_')
    {
        Some(s)
    } else {
        None
    }
}

impl Client {
    /// Creates a new `geoipd` client, validating endpoint, caller, and purpose.
    pub fn new(cfg: Config) -> Result<Self, Error> {
        let endpoint = Endpoint::parse(&cfg.endpoint)?;
        let caller = normalize_label(&cfg.caller).ok_or_else(|| {
            Error::InvalidConfig(format!(
                "caller must match [a-z0-9_-]{{1,32}}: {:?}",
                cfg.caller
            ))
        })?;
        let purpose = normalize_label(&cfg.purpose).ok_or_else(|| {
            Error::InvalidConfig(format!(
                "purpose must match [a-z0-9_-]{{1,32}}: {:?}",
                cfg.purpose
            ))
        })?;
        let timeout = if cfg.timeout.is_zero() {
            DEFAULT_TIMEOUT
        } else {
            cfg.timeout
        };
        let max_items = cfg.cache_size.unwrap_or(DEFAULT_CACHE_SIZE);
        let cache = if max_items > 0 {
            let ttl = if cfg.cache_ttl.is_zero() {
                DEFAULT_CACHE_TTL
            } else {
                cfg.cache_ttl
            };
            let nf_ttl = cfg
                .not_found_cache_ttl
                .unwrap_or(DEFAULT_NOT_FOUND_CACHE_TTL)
                .min(ttl);
            Some(Arc::new(SharedCache::new(max_items, ttl, nf_ttl)))
        } else {
            None
        };
        Ok(Self {
            endpoint,
            caller,
            purpose,
            timeout,
            cache,
        })
    }

    /// Returns a lightweight client view sharing the same cache while sending a
    /// different `X-GeoIP-Purpose` header.
    pub fn with_purpose(&self, purpose: &str) -> Result<Self, Error> {
        let norm = normalize_label(purpose).ok_or_else(|| {
            Error::InvalidConfig(format!(
                "purpose must match [a-z0-9_-]{{1,32}}: {purpose:?}"
            ))
        })?;
        let mut clone = self.clone();
        clone.purpose = norm;
        Ok(clone)
    }

    /// Returns the sanitized endpoint string.
    pub fn endpoint(&self) -> &str {
        self.endpoint.display()
    }

    /// Returns the normalized caller label.
    pub fn caller(&self) -> &str {
        &self.caller
    }

    /// Returns the normalized purpose label.
    pub fn purpose(&self) -> &str {
        &self.purpose
    }

    /// Looks up an IP string via `geoipd` with bounded TTL caching.
    pub async fn lookup(&self, raw_ip: &str) -> Result<Resolved, Error> {
        let ip: IpAddr = raw_ip
            .trim()
            .parse()
            .map_err(|e| Error::InvalidIp(format!("{raw_ip:?}: {e}")))?;
        self.lookup_addr(ip).await
    }

    /// Looks up a parsed [`IpAddr`] via `geoipd` with bounded TTL caching.
    pub async fn lookup_addr(&self, ip: IpAddr) -> Result<Resolved, Error> {
        let key = canonical_ip(ip);
        if let Some(cache) = &self.cache
            && let Some(cached) = cache.get(&key)
        {
            return cached.ok_or(Error::NotFound);
        }

        let payload = serde_json::json!({ "ip": key }).to_string();
        let (status, body) = self.request("POST", LOOKUP_PATH, Some(&payload)).await?;
        if status == 404 {
            if let Some(cache) = &self.cache {
                cache.set(key, None);
            }
            return Err(Error::NotFound);
        }
        if !(200..300).contains(&status) {
            return Err(Error::HttpStatus(status));
        }

        let resolved = parse_lookup_response(&body)?;
        match resolved {
            Some(rec) => {
                if let Some(cache) = &self.cache {
                    cache.set(key, Some(rec.clone()));
                }
                Ok(rec)
            }
            None => {
                if let Some(cache) = &self.cache {
                    cache.set(key, None);
                }
                Err(Error::NotFound)
            }
        }
    }

    /// Fail-open wrapper over [`Client::lookup`]: returns `None` on any error or not-found.
    pub async fn lookup_fail_open(&self, raw_ip: &str) -> Option<Resolved> {
        self.lookup(raw_ip).await.ok()
    }

    /// Queries `geoipd` `/healthz` and `/status`.
    pub async fn status(&self) -> Result<StatusResponse, Error> {
        let (h_status, h_body) = self.request("GET", "/healthz", None).await?;
        if h_status != 200 {
            return Err(Error::HttpStatus(h_status));
        }
        if let Ok(v) = serde_json::from_str::<Value>(&h_body)
            && let Some(s) = v.get("status").and_then(Value::as_str)
            && !s.is_empty()
            && !s.eq_ignore_ascii_case("ok")
        {
            return Err(Error::Decode(format!("geoipd health status {s:?}")));
        }

        let (s_status, s_body) = self.request("GET", "/status", None).await?;
        if s_status != 200 {
            return Err(Error::HttpStatus(s_status));
        }
        parse_status_response(&s_body)
    }

    async fn request(
        &self,
        method: &str,
        path: &str,
        body: Option<&str>,
    ) -> Result<(u16, String), Error> {
        let timeout = self.timeout;
        tokio::time::timeout(timeout, async {
            match &self.endpoint {
                #[cfg(unix)]
                Endpoint::Unix { path: sock_path, .. } => {
                    let mut stream = tokio::net::UnixStream::connect(sock_path)
                        .await
                        .map_err(|e| Error::Transport(format!("unix connect {sock_path}: {e}")))?;
                    send_http1(
                        &mut stream,
                        method,
                        path,
                        "localhost",
                        &self.caller,
                        &self.purpose,
                        body,
                    )
                    .await
                }
                Endpoint::Http {
                    host_port,
                    host_header,
                    base_path,
                    ..
                } => {
                    let mut stream = TcpStream::connect(host_port)
                        .await
                        .map_err(|e| Error::Transport(format!("tcp connect {host_port}: {e}")))?;
                    let full_path = format!("{base_path}{path}");
                    send_http1(
                        &mut stream,
                        method,
                        &full_path,
                        host_header,
                        &self.caller,
                        &self.purpose,
                        body,
                    )
                    .await
                }
            }
        })
        .await
        .map_err(|_| Error::Timeout(timeout))?
    }
}

fn canonical_ip(ip: IpAddr) -> String {
    match ip {
        IpAddr::V4(v4) => v4.to_string(),
        IpAddr::V6(v6) => v6
            .to_ipv4_mapped()
            .map(|v4| v4.to_string())
            .unwrap_or_else(|| v6.to_string()),
    }
}

async fn send_http1<S>(
    stream: &mut S,
    method: &str,
    path: &str,
    host: &str,
    caller: &str,
    purpose: &str,
    body: Option<&str>,
) -> Result<(u16, String), Error>
where
    S: AsyncRead + AsyncWrite + Unpin,
{
    let req = match body {
        Some(payload) => format!(
            "{method} {path} HTTP/1.1\r\n\
             Host: {host}\r\n\
             Content-Type: application/json\r\n\
             Connect-Protocol-Version: 1\r\n\
             {HEADER_CALLER}: {caller}\r\n\
             {HEADER_PURPOSE}: {purpose}\r\n\
             Content-Length: {}\r\n\
             Connection: close\r\n\r\n\
             {payload}",
            payload.len()
        ),
        None => format!(
            "{method} {path} HTTP/1.1\r\n\
             Host: {host}\r\n\
             {HEADER_CALLER}: {caller}\r\n\
             {HEADER_PURPOSE}: {purpose}\r\n\
             Connection: close\r\n\r\n"
        ),
    };
    stream
        .write_all(req.as_bytes())
        .await
        .map_err(|e| Error::Transport(format!("write failed: {e}")))?;
    stream
        .flush()
        .await
        .map_err(|e| Error::Transport(format!("flush failed: {e}")))?;

    let mut raw = Vec::with_capacity(1024);
    let mut limited = stream.take(MAX_RESPONSE_BYTES as u64);
    limited
        .read_to_end(&mut raw)
        .await
        .map_err(|e| Error::Transport(format!("read failed: {e}")))?;
    parse_http1_response(&raw)
}

fn parse_http1_response(raw: &[u8]) -> Result<(u16, String), Error> {
    let sep = raw
        .windows(4)
        .position(|w| w == b"\r\n\r\n")
        .ok_or_else(|| Error::Decode("missing HTTP/1.1 header terminator".to_string()))?;
    let head = std::str::from_utf8(&raw[..sep])
        .map_err(|e| Error::Decode(format!("non-utf8 headers: {e}")))?;
    let mut lines = head.lines();
    let status_line = lines.next().unwrap_or("");
    let status_code: u16 = status_line
        .split_whitespace()
        .nth(1)
        .and_then(|s| s.parse().ok())
        .ok_or_else(|| Error::Decode(format!("invalid status line: {status_line:?}")))?;
    let chunked = lines.any(|line| {
        line.split_once(':').is_some_and(|(k, v)| {
            k.trim().eq_ignore_ascii_case("transfer-encoding")
                && v.to_ascii_lowercase().contains("chunked")
        })
    });
    let body_bytes = &raw[sep + 4..];
    let body = if chunked {
        decode_chunked_body(body_bytes)?
    } else {
        std::str::from_utf8(body_bytes)
            .map(str::to_string)
            .map_err(|e| Error::Decode(format!("non-utf8 body: {e}")))?
    };
    Ok((status_code, body))
}

fn decode_chunked_body(mut data: &[u8]) -> Result<String, Error> {
    let mut out = Vec::new();
    loop {
        let Some(pos) = data.windows(2).position(|w| w == b"\r\n") else {
            return Err(Error::Decode("truncated chunked body".to_string()));
        };
        let size_str = std::str::from_utf8(&data[..pos])
            .map_err(|e| Error::Decode(format!("chunk size utf8: {e}")))?
            .split(';')
            .next()
            .unwrap_or("")
            .trim();
        let size = usize::from_str_radix(size_str, 16)
            .map_err(|e| Error::Decode(format!("invalid chunk size {size_str:?}: {e}")))?;
        data = &data[pos + 2..];
        if size == 0 {
            break;
        }
        if data.len() < size + 2 {
            return Err(Error::Decode("truncated chunk payload".to_string()));
        }
        out.extend_from_slice(&data[..size]);
        data = &data[size + 2..];
    }
    String::from_utf8(out).map_err(|e| Error::Decode(format!("chunked utf8: {e}")))
}

fn parse_lookup_response(body: &str) -> Result<Option<Resolved>, Error> {
    let value: Value =
        serde_json::from_str(body).map_err(|e| Error::Decode(format!("invalid JSON: {e}")))?;
    let Some(obj) = value.get("resolved").and_then(Value::as_object) else {
        return Ok(None);
    };
    Ok(Some(Resolved {
        ip: str_field(obj, &["ip"]),
        country: str_field(obj, &["country"]),
        country_name: str_field(obj, &["countryName", "country_name"]),
        region: str_field(obj, &["region"]),
        region_name: str_field(obj, &["regionName", "region_name"]),
        city: str_field(obj, &["city"]),
        city_name_zh: str_field(obj, &["cityNameZh", "city_name_zh"]),
        subdivision_code: str_field(obj, &["subdivisionCode", "subdivision_code"]),
        timezone: str_field(obj, &["timezone"]),
        asn: flex_i64(obj.get("asn")),
        asn_org: str_field(obj, &["asnOrg", "asn_org"]),
        isp: str_field(obj, &["isp"]),
        source: str_field(obj, &["source"]),
        is_private: bool_field(obj, &["isPrivate", "is_private"]),
        ip_scope: str_field(obj, &["ipScope", "ip_scope"]),
    }))
}

fn parse_status_response(body: &str) -> Result<StatusResponse, Error> {
    let value: Value =
        serde_json::from_str(body).map_err(|e| Error::Decode(format!("invalid status JSON: {e}")))?;
    let Some(obj) = value.as_object() else {
        return Err(Error::Decode("status JSON is not an object".to_string()));
    };
    let mut sources = Vec::new();
    if let Some(arr) = obj.get("sources").and_then(Value::as_array) {
        for item in arr {
            if let Some(so) = item.as_object() {
                sources.push(SourceStatus {
                    name: str_field(so, &["name"]),
                    format: str_field(so, &["format"]),
                    edition: str_field(so, &["edition"]),
                    build_epoch: flex_i64(so.get("build_epoch").or_else(|| so.get("buildEpoch"))),
                    loaded: bool_field(so, &["loaded"]),
                });
            }
        }
    }
    Ok(StatusResponse {
        service: str_field(obj, &["service"]),
        version: str_field(obj, &["version"]),
        sources,
        queries_total: obj
            .get("queries_total")
            .and_then(Value::as_u64)
            .unwrap_or(0),
        errors_total: obj.get("errors_total").and_then(Value::as_u64).unwrap_or(0),
    })
}

fn str_field(obj: &serde_json::Map<String, Value>, keys: &[&str]) -> String {
    for k in keys {
        if let Some(s) = obj.get(*k).and_then(Value::as_str) {
            let trimmed = s.trim();
            if !trimmed.is_empty() {
                return trimmed.to_string();
            }
        }
    }
    String::new()
}

fn bool_field(obj: &serde_json::Map<String, Value>, keys: &[&str]) -> bool {
    keys.iter()
        .any(|k| obj.get(*k).and_then(Value::as_bool).unwrap_or(false))
}

fn flex_i64(val: Option<&Value>) -> i64 {
    match val {
        Some(Value::Number(n)) => n.as_i64().unwrap_or(0),
        Some(Value::String(s)) => s.trim().parse::<i64>().unwrap_or(0),
        _ => 0,
    }
}

/// Monotonic, thread-safe error log rate limiter.
///
/// Emits the first error immediately (`Some(0)`), suppresses subsequent errors
/// within `interval`, and reports how many errors were suppressed on the next
/// emission (`Some(suppressed)`).
pub struct ErrorRateLimiter {
    interval: Duration,
    state: Mutex<ErrorRateState>,
}

struct ErrorRateState {
    last_emit: Option<Instant>,
    suppressed: u64,
}

impl ErrorRateLimiter {
    /// Creates a limiter with the given minimum emission interval
    /// (zero uses [`DEFAULT_ERROR_LOG_INTERVAL`]).
    pub fn new(interval: Duration) -> Self {
        let interval = if interval.is_zero() {
            DEFAULT_ERROR_LOG_INTERVAL
        } else {
            interval
        };
        Self {
            interval,
            state: Mutex::new(ErrorRateState {
                last_emit: None,
                suppressed: 0,
            }),
        }
    }

    /// Returns `Some(suppressed)` if an error log should be emitted now, or
    /// `None` if it was suppressed within the current window.
    pub fn allow(&self) -> Option<u64> {
        self.allow_at(Instant::now())
    }

    /// Deterministic version of [`Self::allow`] taking an explicit timestamp.
    pub fn allow_at(&self, now: Instant) -> Option<u64> {
        let mut guard = self.state.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(last) = guard.last_emit
            && now.saturating_duration_since(last) < self.interval
        {
            guard.suppressed = guard.suppressed.saturating_add(1);
            return None;
        }
        guard.last_emit = Some(now);
        let dropped = guard.suppressed;
        guard.suppressed = 0;
        Some(dropped)
    }
}

/// Formats a [`Resolved`] record into a human-friendly location string matching the Go SDK:
/// - CN: deduplicated region + Chinese city (or `"中国"` when both are empty);
/// - non-CN: deduplicated country + region + city;
/// - Private IPs return `""`.
pub fn format_location(r: &Resolved) -> String {
    if r.is_private {
        return String::new();
    }
    if r.country.trim().eq_ignore_ascii_case("CN") {
        let reg = pick_valid(&[&r.region_name, &r.region]);
        let city = pick_valid(&[&r.city_name_zh, &r.city]);
        let parts = dedupe_segments(&[reg, city]);
        if parts.is_empty() {
            return "中国".to_string();
        }
        return parts.join(" ");
    }
    let country = pick_valid(&[&r.country_name, &r.country]);
    let reg = pick_valid(&[&r.region_name, &r.region]);
    let city = pick_valid(&[&r.city, &r.city_name_zh]);
    dedupe_segments(&[country, reg, city]).join(" ")
}

fn pick_valid<'a>(candidates: &[&'a str]) -> &'a str {
    for c in candidates {
        let s = c.trim();
        if !is_placeholder(s) {
            return s;
        }
    }
    ""
}

fn dedupe_segments<'a>(segments: &[&'a str]) -> Vec<&'a str> {
    let mut out: Vec<&'a str> = Vec::with_capacity(segments.len());
    for s in segments {
        let s = s.trim();
        if is_placeholder(s) {
            continue;
        }
        if out.last().copied() == Some(s) {
            continue;
        }
        out.push(s);
    }
    out
}

fn is_placeholder(s: &str) -> bool {
    matches!(s, "" | "0" | "Reserved" | "内网IP" | "localhost")
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use tokio::net::TcpListener;

    #[test]
    fn validates_config_and_labels() {
        assert_eq!(normalize_label(" Fetch-Gateway "), Some("fetch-gateway".into()));
        assert_eq!(normalize_label("bad caller"), None);
        assert_eq!(normalize_label(""), None);
        assert_eq!(normalize_label(&"a".repeat(33)), None);

        for cfg in [
            Config::new("", "svc", "op"),
            Config::new("http://127.0.0.1:8089", "", "op"),
            Config::new("http://127.0.0.1:8089", "svc", "bad/op"),
            Config::new("ftp://127.0.0.1:8089", "svc", "op"),
            Config::new("http://u:p@127.0.0.1:8089", "svc", "op"),
            Config::new("http://127.0.0.1:8089?x=1", "svc", "op"),
            Config::new("unix://", "svc", "op"),
        ] {
            assert!(Client::new(cfg).is_err());
        }
    }

    #[test]
    fn formats_locations() {
        assert_eq!(
            format_location(&Resolved {
                country: "CN".into(),
                region_name: "浙江省".into(),
                city_name_zh: "杭州市".into(),
                ..Default::default()
            }),
            "浙江省 杭州市"
        );
        assert_eq!(
            format_location(&Resolved {
                country: "CN".into(),
                region_name: "北京市".into(),
                city_name_zh: "北京市".into(),
                ..Default::default()
            }),
            "北京市"
        );
        assert_eq!(
            format_location(&Resolved {
                country: "CN".into(),
                ..Default::default()
            }),
            "中国"
        );
        assert_eq!(
            format_location(&Resolved {
                country: "US".into(),
                country_name: "United States".into(),
                region_name: "California".into(),
                city: "Mountain View".into(),
                ..Default::default()
            }),
            "United States California Mountain View"
        );
        assert_eq!(
            format_location(&Resolved {
                country: "US".into(),
                is_private: true,
                ..Default::default()
            }),
            ""
        );
    }

    #[tokio::test]
    async fn http_lookup_headers_cache_with_purpose_and_status() {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let addr = listener.local_addr().expect("addr");
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_srv = Arc::clone(&hits);

        let srv = tokio::spawn(async move {
            loop {
                let Ok((mut conn, _)) = listener.accept().await else {
                    break;
                };
                let hits_inner = Arc::clone(&hits_srv);
                tokio::spawn(async move {
                    let mut buf = vec![0u8; 4096];
                    let n = conn.read(&mut buf).await.unwrap_or(0);
                    let req = String::from_utf8_lossy(&buf[..n]).to_string();
                    let first_line = req.lines().next().unwrap_or("");
                    let (status_line, body, chunked) = if first_line.starts_with("GET /healthz ") {
                        ("HTTP/1.1 200 OK", r#"{"status":"ok"}"#.to_string(), false)
                    } else if first_line.starts_with("GET /status ") {
                        (
                            "HTTP/1.1 200 OK",
                            r#"{"service":"geoipd","version":"v1.1.0","sources":[{"name":"maxmind_city","loaded":true,"build_epoch":1798588800}]}"#.to_string(),
                            false,
                        )
                    } else {
                        hits_inner.fetch_add(1, Ordering::SeqCst);
                        assert!(req.contains("Connect-Protocol-Version: 1"));
                        assert!(req.contains("X-GeoIP-Caller: fetch-gateway"));
                        if req.contains("8.8.8.8") {
                            assert!(req.contains("X-GeoIP-Purpose: egress_timezone"));
                            (
                                "HTTP/1.1 200 OK",
                                r#"{"resolved":{"ip":"8.8.8.8","country":"US","countryName":"United States","regionName":"California","city":"Mountain View","timezone":"America/Los_Angeles","asn":"15169","asnOrg":"Google LLC","ipScope":"public"}}"#.to_string(),
                                true,
                            )
                        } else if req.contains("10.0.0.5") {
                            assert!(req.contains("X-GeoIP-Purpose: risk_check"));
                            (
                                "HTTP/1.1 200 OK",
                                r#"{"resolved":{"ip":"10.0.0.5","isPrivate":true,"ipScope":"private"}}"#.to_string(),
                                false,
                            )
                        } else if req.contains("1.1.1.1") {
                            ("HTTP/1.1 404 Not Found", r#"{"code":"not_found"}"#.to_string(), false)
                        } else {
                            ("HTTP/1.1 500 Internal Server Error", String::new(), false)
                        }
                    };

                    let resp = if chunked {
                        format!(
                            "{status_line}\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n{:x}\r\n{body}\r\n0\r\n\r\n",
                            body.len()
                        )
                    } else {
                        format!(
                            "{status_line}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                            body.len()
                        )
                    };
                    let _ = conn.write_all(resp.as_bytes()).await;
                });
            }
        });

        let client = Client::new(Config::new(
            format!("http://{addr}"),
            "Fetch-Gateway",
            "Egress_Timezone",
        ))
        .expect("client");

        // 1. Lookup + chunked decoding + protojson string ASN
        let res = client.lookup("8.8.8.8").await.expect("lookup 8.8.8.8");
        assert_eq!(res.country, "US");
        assert_eq!(res.asn, 15169);
        assert_eq!(res.asn_org, "Google LLC");
        assert_eq!(res.timezone, "America/Los_Angeles");

        // 2. IPv4-mapped IPv6 hits cache
        let _ = client.lookup("::ffff:8.8.8.8").await.expect("cached");
        assert_eq!(hits.load(Ordering::SeqCst), 1);

        // 3. with_purpose shares cache and sends updated purpose header on miss
        let risk = client.with_purpose("risk_check").expect("with_purpose");
        let priv_res = risk.lookup("10.0.0.5").await.expect("lookup private");
        assert!(priv_res.is_private);
        assert_eq!(priv_res.ip_scope, "private");
        assert_eq!(hits.load(Ordering::SeqCst), 2);

        // 4. 404 is cached
        assert_eq!(client.lookup("1.1.1.1").await, Err(Error::NotFound));
        assert_eq!(client.lookup("1.1.1.1").await, Err(Error::NotFound));
        assert_eq!(hits.load(Ordering::SeqCst), 3);

        // 5. 500 is NOT cached
        assert_eq!(client.lookup("2.2.2.2").await, Err(Error::HttpStatus(500)));
        assert_eq!(client.lookup("2.2.2.2").await, Err(Error::HttpStatus(500)));
        assert_eq!(hits.load(Ordering::SeqCst), 5);
        assert_eq!(client.lookup_fail_open("2.2.2.2").await, None);

        // 6. /healthz + /status
        let st = client.status().await.expect("status");
        assert_eq!(st.service, "geoipd");
        assert_eq!(st.sources.len(), 1);
        assert_eq!(st.sources[0].build_epoch, 1798588800);

        srv.abort();
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn unix_domain_socket_lookup() {
        let sock_path =
            std::env::temp_dir().join(format!("geoip-client-sdk-{}.sock", std::process::id()));
        let _ = std::fs::remove_file(&sock_path);
        let listener = tokio::net::UnixListener::bind(&sock_path).expect("bind uds");

        let srv = tokio::spawn(async move {
            let (mut conn, _) = listener.accept().await.expect("accept");
            let mut buf = vec![0u8; 4096];
            let n = conn.read(&mut buf).await.expect("read");
            let req = String::from_utf8_lossy(&buf[..n]);
            assert!(req.contains("X-GeoIP-Caller: fetch-gateway"));
            assert!(req.contains("X-GeoIP-Purpose: egress_timezone"));
            let body = r#"{"resolved":{"ip":"114.114.114.114","country":"CN","regionName":"江苏省","cityNameZh":"南京市","timezone":"Asia/Shanghai"}}"#;
            let resp = format!(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
            conn.write_all(resp.as_bytes()).await.expect("write");
        });

        let client = Client::new(Config::new(
            format!("unix://{}", sock_path.display()),
            "fetch-gateway",
            "egress_timezone",
        ))
        .expect("client");
        let res = client.lookup("114.114.114.114").await.expect("uds lookup");
        assert_eq!(format_location(&res), "江苏省 南京市");
        assert_eq!(res.timezone, "Asia/Shanghai");

        srv.await.expect("server");
        let _ = std::fs::remove_file(&sock_path);
    }

    #[test]
    fn rate_limits_errors() {
        let limiter = ErrorRateLimiter::new(Duration::from_secs(60));
        let t0 = Instant::now();
        assert_eq!(limiter.allow_at(t0), Some(0));
        assert_eq!(limiter.allow_at(t0 + Duration::from_secs(10)), None);
        assert_eq!(limiter.allow_at(t0 + Duration::from_secs(59)), None);
        assert_eq!(limiter.allow_at(t0 + Duration::from_secs(60)), Some(2));
        assert_eq!(limiter.allow_at(t0 + Duration::from_secs(61)), None);
        assert_eq!(limiter.allow_at(t0 + Duration::from_secs(125)), Some(1));
    }
}
