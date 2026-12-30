// Package geoipclient provides a lightweight, zero-dependency Connect JSON over
// UDS/HTTP client for geoipd (/geoip.v1.GeoIPService/Lookup, /healthz, /status).
//
// It enforces caller/purpose observability headers (X-GeoIP-Caller and
// X-GeoIP-Purpose), provides a concurrency-safe bounded LRU TTL cache, and is
// strictly fail-open on lookups.
package geoipclient

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultEndpoint is the default local Unix Domain Socket for geoipd.
	DefaultEndpoint = "unix:///run/geoip/geoipd.sock"
	// DefaultTimeout bounds each geoipd RPC to keep caller hot paths low-latency.
	DefaultTimeout = 300 * time.Millisecond
	// DefaultCacheSize is the default maximum number of cached IPs (bounded LRU).
	DefaultCacheSize = 4096
	// DefaultCacheTTL is the default cache TTL for resolved IP records.
	DefaultCacheTTL = 5 * time.Minute
	// DefaultNotFoundCacheTTL is the default shorter cache TTL for 404/empty records.
	DefaultNotFoundCacheTTL = time.Minute
	// DefaultErrorLogInterval is the default minimum interval between rate-limited error logs.
	DefaultErrorLogInterval = time.Minute

	// HeaderCaller identifies the calling service on every geoipd request.
	HeaderCaller = "X-GeoIP-Caller"
	// HeaderPurpose identifies the low-cardinality business purpose on every request.
	HeaderPurpose = "X-GeoIP-Purpose"

	lookupPath      = "/geoip.v1.GeoIPService/Lookup"
	maxLabelLen     = 32
	maxResponseSize = 256 << 10
)

// Config configures a geoipd client.
type Config struct {
	// Endpoint accepts unix:///path/to.sock, unix:/path/to.sock, or http(s)://host:port.
	// When empty, New returns (nil, nil) so optional callers disable lookups cleanly.
	Endpoint string
	// Caller identifies the calling service (required when Endpoint is non-empty),
	// e.g. "auth-service", "api-backend", "web-analytics".
	// Must match [a-z0-9_-]{1,32} after trim/lowercase normalization.
	Caller string
	// Purpose identifies the bounded low-cardinality use case (required when Endpoint is non-empty),
	// e.g. "login_audit", "login_session", "visitor_analytics".
	// Must match [a-z0-9_-]{1,32} after trim/lowercase normalization.
	Purpose string

	// Timeout bounds each HTTP/UDS request. Zero uses DefaultTimeout (300ms).
	Timeout time.Duration
	// CacheSize caps in-memory LRU cache entries. Zero uses DefaultCacheSize (4096); <0 disables caching.
	CacheSize int
	// CacheTTL sets positive cache TTL. Zero uses DefaultCacheTTL (5m).
	CacheTTL time.Duration
	// NotFoundCacheTTL sets cache TTL for HTTP 404 / empty responses.
	// Zero uses DefaultNotFoundCacheTTL (1m); <0 disables negative caching.
	NotFoundCacheTTL time.Duration

	// HTTPClient optionally overrides the underlying HTTP client (primarily for tests).
	HTTPClient *http.Client
	// Now optionally overrides the clock (primarily for tests).
	Now func() time.Time
	// OnError is an optional hook called on lookup/status transport or decode failures.
	OnError func(ctx context.Context, op string, err error)
}

// Resolved holds the resolved geographic and network metadata returned by geoipd.
type Resolved struct {
	IP              string `json:"ip,omitempty"`
	Country         string `json:"country,omitempty"`
	CountryName     string `json:"countryName,omitempty"`
	Region          string `json:"region,omitempty"`
	RegionName      string `json:"regionName,omitempty"`
	City            string `json:"city,omitempty"`
	CityNameZh      string `json:"cityNameZh,omitempty"`
	SubdivisionCode string `json:"subdivisionCode,omitempty"`
	Timezone        string `json:"timezone,omitempty"`
	ASN             int64  `json:"asn,omitempty"`
	ASNOrg          string `json:"asnOrg,omitempty"`
	ISP             string `json:"isp,omitempty"`
	Source          string `json:"source,omitempty"`
	IsPrivate       bool   `json:"isPrivate,omitempty"`
	IPScope         string `json:"ipScope,omitempty"`
}

// SourceStatus describes a loaded data source from geoipd /status.
type SourceStatus struct {
	Name       string `json:"name"`
	Format     string `json:"format,omitempty"`
	Edition    string `json:"edition,omitempty"`
	BuildEpoch int64  `json:"build_epoch,omitempty"`
	Loaded     bool   `json:"loaded"`
}

// StatusResponse is the subset of geoipd /status exposed to callers.
type StatusResponse struct {
	Service      string         `json:"service"`
	Version      string         `json:"version"`
	Sources      []SourceStatus `json:"sources"`
	QueriesTotal uint64         `json:"queries_total"`
	ErrorsTotal  uint64         `json:"errors_total"`
}

type cacheEntry struct {
	key       string
	value     Resolved
	found     bool
	expiresAt time.Time
}

type sharedCache struct {
	mu          sync.Mutex
	maxItems    int
	ttl         time.Duration
	notFoundTTL time.Duration
	now         func() time.Time
	items       map[string]*list.Element
	order       *list.List
}

// Client queries geoipd over UDS or HTTP with bounded LRU caching and mandatory
// caller/purpose observability headers. All lookup/close methods are nil-receiver safe.
type Client struct {
	httpClient *http.Client
	transport  *http.Transport
	baseURL    string
	endpoint   string
	caller     string
	purpose    string
	timeout    time.Duration
	onError    func(ctx context.Context, op string, err error)
	cache      *sharedCache
	ownsConn   bool
}

// NormalizeLabel trims and lowercases a caller or purpose label and validates
// that it matches [a-z0-9_-]{1,32}.
func NormalizeLabel(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || len(s) > maxLabelLen {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return "", false
	}
	return s, true
}

// New creates a geoipd Client. When cfg.Endpoint is empty, New returns (nil, nil)
// so services with optional GeoIP configuration disable lookups cleanly.
func New(cfg Config) (*Client, error) {
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		return nil, nil
	}
	caller, ok := NormalizeLabel(cfg.Caller)
	if !ok {
		return nil, fmt.Errorf("geoip client caller must match [a-z0-9_-]{1,32}: %q", cfg.Caller)
	}
	purpose, ok := NormalizeLabel(cfg.Purpose)
	if !ok {
		return nil, fmt.Errorf("geoip client purpose must match [a-z0-9_-]{1,32}: %q", cfg.Purpose)
	}
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("geoip client timeout cannot be negative: %s", cfg.Timeout)
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}

	transport, baseURL, displayEndpoint, err := buildTransport(endpoint, cfg.HTTPClient != nil)
	if err != nil {
		return nil, err
	}
	httpClient := cfg.HTTPClient
	ownsConn := false
	if httpClient == nil {
		httpClient = &http.Client{Transport: transport}
		ownsConn = true
	}

	var cache *sharedCache
	if cfg.CacheSize >= 0 {
		maxItems := cfg.CacheSize
		if maxItems == 0 {
			maxItems = DefaultCacheSize
		}
		ttl := cfg.CacheTTL
		if ttl <= 0 {
			ttl = DefaultCacheTTL
		}
		nfTTL := cfg.NotFoundCacheTTL
		if nfTTL == 0 {
			nfTTL = DefaultNotFoundCacheTTL
		}
		if nfTTL > ttl {
			nfTTL = ttl
		}
		nowFn := cfg.Now
		if nowFn == nil {
			nowFn = time.Now
		}
		cache = &sharedCache{
			maxItems:    maxItems,
			ttl:         ttl,
			notFoundTTL: nfTTL,
			now:         nowFn,
			items:       make(map[string]*list.Element),
			order:       list.New(),
		}
	}

	return &Client{
		httpClient: httpClient,
		transport:  transport,
		baseURL:    baseURL,
		endpoint:   displayEndpoint,
		caller:     caller,
		purpose:    purpose,
		timeout:    timeout,
		onError:    cfg.OnError,
		cache:      cache,
		ownsConn:   ownsConn,
	}, nil
}

// WithPurpose returns a lightweight client view sharing the same connection pool
// and cache while sending a different X-GeoIP-Purpose header.
func (c *Client) WithPurpose(purpose string) (*Client, error) {
	if c == nil {
		return nil, nil
	}
	norm, ok := NormalizeLabel(purpose)
	if !ok {
		return nil, fmt.Errorf("geoip client purpose must match [a-z0-9_-]{1,32}: %q", purpose)
	}
	clone := *c
	clone.purpose = norm
	clone.ownsConn = false
	return &clone, nil
}

// Endpoint returns the sanitized endpoint string (e.g. "unix:///run/geoip/geoipd.sock").
func (c *Client) Endpoint() string {
	if c == nil {
		return ""
	}
	return c.endpoint
}

// Caller returns the normalized caller label.
func (c *Client) Caller() string {
	if c == nil {
		return ""
	}
	return c.caller
}

// Purpose returns the normalized purpose label.
func (c *Client) Purpose() string {
	if c == nil {
		return ""
	}
	return c.purpose
}

// Close releases idle HTTP/UDS connections on the primary client. Nil-receiver safe.
func (c *Client) Close() {
	if c != nil && c.ownsConn && c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

// Lookup resolves an IP string via geoipd with bounded LRU caching.
// It is strictly fail-open: invalid IPs, nil clients, not-found responses, and
// network/timeout errors return (Resolved{}, false).
func (c *Client) Lookup(ctx context.Context, rawIP string) (Resolved, bool) {
	if c == nil || c.httpClient == nil {
		return Resolved{}, false
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
	if err != nil {
		return Resolved{}, false
	}
	return c.LookupAddr(ctx, addr)
}

// LookupAddr resolves a parsed netip.Addr via geoipd with bounded LRU caching.
func (c *Client) LookupAddr(ctx context.Context, addr netip.Addr) (Resolved, bool) {
	if c == nil || c.httpClient == nil || !addr.IsValid() {
		return Resolved{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key := addr.Unmap().String()
	if c.cache != nil {
		if val, found, hit := c.cache.get(key); hit {
			return val, found
		}
	}
	if ctx.Err() != nil {
		return Resolved{}, false
	}

	val, found, cacheable := c.query(ctx, key)
	if cacheable && c.cache != nil {
		c.cache.set(key, val, found)
	}
	return val, found
}

// Status queries geoipd /healthz and /status.
func (c *Client) Status(ctx context.Context) (StatusResponse, error) {
	if c == nil || c.httpClient == nil {
		return StatusResponse{}, errors.New("geoip client disabled")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	hReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.baseURL+"/healthz", nil)
	if err != nil {
		c.reportError(reqCtx, "healthz_request", err)
		return StatusResponse{}, err
	}
	c.setObservabilityHeaders(hReq)
	hResp, err := c.httpClient.Do(hReq)
	if err != nil {
		c.reportError(reqCtx, "healthz", err)
		return StatusResponse{}, err
	}
	hBody, _ := io.ReadAll(io.LimitReader(hResp.Body, maxResponseSize))
	_ = hResp.Body.Close()
	if hResp.StatusCode != http.StatusOK {
		err = fmt.Errorf("geoipd /healthz status %d", hResp.StatusCode)
		c.reportError(reqCtx, "healthz", err)
		return StatusResponse{}, err
	}
	var health struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(hBody, &health); err == nil && health.Status != "" && !strings.EqualFold(health.Status, "ok") {
		return StatusResponse{}, fmt.Errorf("geoipd health status %q", health.Status)
	}

	sReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.baseURL+"/status", nil)
	if err != nil {
		c.reportError(reqCtx, "status_request", err)
		return StatusResponse{}, err
	}
	c.setObservabilityHeaders(sReq)
	sResp, err := c.httpClient.Do(sReq)
	if err != nil {
		c.reportError(reqCtx, "status", err)
		return StatusResponse{}, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(sResp.Body, maxResponseSize))
		_ = sResp.Body.Close()
	}()
	if sResp.StatusCode != http.StatusOK {
		err = fmt.Errorf("geoipd /status status %d", sResp.StatusCode)
		c.reportError(reqCtx, "status", err)
		return StatusResponse{}, err
	}

	raw, err := io.ReadAll(io.LimitReader(sResp.Body, maxResponseSize))
	if err != nil {
		c.reportError(reqCtx, "status_read", err)
		return StatusResponse{}, err
	}
	var wire wireStatusResponse
	if err := json.Unmarshal(raw, &wire); err != nil {
		c.reportError(reqCtx, "status_decode", err)
		return StatusResponse{}, err
	}
	out := StatusResponse{
		Service:      wire.Service,
		Version:      wire.Version,
		QueriesTotal: wire.QueriesTotal,
		ErrorsTotal:  wire.ErrorsTotal,
		Sources:      make([]SourceStatus, 0, len(wire.Sources)),
	}
	for _, s := range wire.Sources {
		epoch := int64(s.BuildEpoch)
		if epoch == 0 {
			epoch = int64(s.BuildEpochCamel)
		}
		out.Sources = append(out.Sources, SourceStatus{
			Name:       s.Name,
			Format:     s.Format,
			Edition:    s.Edition,
			BuildEpoch: epoch,
			Loaded:     s.Loaded,
		})
	}
	return out, nil
}

func (c *Client) setObservabilityHeaders(req *http.Request) {
	req.Header.Set(HeaderCaller, c.caller)
	req.Header.Set(HeaderPurpose, c.purpose)
}

func (c *Client) reportError(ctx context.Context, op string, err error) {
	if c.onError != nil && err != nil {
		c.onError(ctx, op, err)
	}
}

// RateLimitOnError wraps an error callback so it fires at most once per interval,
// passing the number of suppressed errors since the previous invocation.
// If interval <= 0, DefaultErrorLogInterval (1m) is used. If fn is nil, it returns nil.
func RateLimitOnError(
	interval time.Duration,
	fn func(ctx context.Context, op string, err error, suppressed uint64),
) func(ctx context.Context, op string, err error) {
	return RateLimitOnErrorWithClock(interval, nil, fn)
}

// RateLimitOnErrorWithClock is like RateLimitOnError with a custom clock (primarily for tests).
func RateLimitOnErrorWithClock(
	interval time.Duration,
	now func() time.Time,
	fn func(ctx context.Context, op string, err error, suppressed uint64),
) func(ctx context.Context, op string, err error) {
	if fn == nil {
		return nil
	}
	if interval <= 0 {
		interval = DefaultErrorLogInterval
	}
	if now == nil {
		now = time.Now
	}
	var lastUnixNano atomic.Int64
	var suppressed atomic.Uint64
	return func(ctx context.Context, op string, err error) {
		if err == nil {
			return
		}
		nowNano := now().UnixNano()
		if nowNano <= 0 {
			nowNano = 1
		}
		for {
			prev := lastUnixNano.Load()
			if prev != 0 && nowNano-prev < interval.Nanoseconds() {
				suppressed.Add(1)
				return
			}
			if lastUnixNano.CompareAndSwap(prev, nowNano) {
				dropped := suppressed.Swap(0)
				fn(ctx, op, err, dropped)
				return
			}
		}
	}
}

func (c *Client) query(parent context.Context, ip string) (Resolved, bool, bool) {
	payload, err := json.Marshal(struct {
		IP string `json:"ip"`
	}{IP: ip})
	if err != nil {
		return Resolved{}, false, false
	}

	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+lookupPath, bytes.NewReader(payload))
	if err != nil {
		return Resolved{}, false, false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	c.setObservabilityHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.reportError(ctx, "lookup", err)
		return Resolved{}, false, false
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseSize))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusNotFound {
		return Resolved{}, false, true
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		c.reportError(ctx, "lookup", fmt.Errorf("geoipd status %d", resp.StatusCode))
		return Resolved{}, false, false
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		c.reportError(ctx, "lookup_read", err)
		return Resolved{}, false, false
	}
	var out wireLookupResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		c.reportError(ctx, "lookup_decode", err)
		return Resolved{}, false, false
	}
	if out.Resolved == nil {
		return Resolved{}, false, true
	}
	return out.Resolved.toResolved(), true, true
}

func buildTransport(endpoint string, customClient bool) (*http.Transport, string, string, error) {
	if sockPath, ok := cutUnixPrefix(endpoint); ok {
		sockPath = strings.TrimSpace(sockPath)
		if sockPath == "" {
			return nil, "", "", fmt.Errorf("geoip unix endpoint missing socket path: %q", endpoint)
		}
		display := "unix://" + sockPath
		if customClient {
			return nil, "http://unix", display, nil
		}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
			MaxIdleConns:        16,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     60 * time.Second,
		}
		return tr, "http://unix", display, nil
	}

	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, "", "", errors.New("invalid geoip endpoint URL (only unix:// or http(s):// supported)")
	}
	if u.User != nil {
		return nil, "", "", errors.New("geoip endpoint must not contain userinfo credentials")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, "", "", errors.New("unsupported geoip endpoint (only unix:// or http(s):// supported)")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, "", "", errors.New("geoip endpoint must not contain query or fragment")
	}
	baseURL := strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/")
	if customClient {
		return nil, baseURL, baseURL, nil
	}
	var dialer net.Dialer
	dialer.Timeout = 5 * time.Second
	tr := &http.Transport{
		DialContext:         dialer.DialContext,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     60 * time.Second,
	}
	return tr, baseURL, baseURL, nil
}

func cutUnixPrefix(endpoint string) (string, bool) {
	if s, ok := strings.CutPrefix(endpoint, "unix://"); ok {
		return s, true
	}
	if s, ok := strings.CutPrefix(endpoint, "unix:"); ok {
		return s, true
	}
	return "", false
}

func (c *sharedCache) get(key string) (Resolved, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return Resolved{}, false, false
	}
	ent := elem.Value.(*cacheEntry)
	if !c.now().Before(ent.expiresAt) {
		c.order.Remove(elem)
		delete(c.items, key)
		return Resolved{}, false, false
	}
	c.order.MoveToFront(elem)
	return ent.value, ent.found, true
}

func (c *sharedCache) set(key string, val Resolved, found bool) {
	ttl := c.ttl
	if !found {
		if c.notFoundTTL <= 0 {
			return
		}
		ttl = c.notFoundTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	exp := c.now().Add(ttl)
	if elem, ok := c.items[key]; ok {
		ent := elem.Value.(*cacheEntry)
		ent.value = val
		ent.found = found
		ent.expiresAt = exp
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(&cacheEntry{key: key, value: val, found: found, expiresAt: exp})
	c.items[key] = elem
	for c.order.Len() > c.maxItems {
		back := c.order.Back()
		if back == nil {
			break
		}
		ent := back.Value.(*cacheEntry)
		c.order.Remove(back)
		delete(c.items, ent.key)
	}
}

// FormatLocation formats a Resolved record into a human-friendly display string:
//   - CN: deduplicated region + Chinese city (e.g. "浙江省 杭州市", "北京市"), or "中国" if both empty;
//   - non-CN: deduplicated country + region + city;
//   - Private IPs return "" so callers can choose their own private/LAN label.
func FormatLocation(r Resolved) string {
	if r.IsPrivate {
		return ""
	}
	countryCode := strings.ToUpper(strings.TrimSpace(r.Country))
	if countryCode == "CN" {
		reg := pickValid(r.RegionName, r.Region)
		city := pickValid(r.CityNameZh, r.City)
		parts := dedupeSegments(reg, city)
		if len(parts) == 0 {
			return "中国"
		}
		return strings.Join(parts, " ")
	}
	country := pickValid(r.CountryName, r.Country)
	reg := pickValid(r.RegionName, r.Region)
	city := pickValid(r.City, r.CityNameZh)
	return strings.Join(dedupeSegments(country, reg, city), " ")
}

func pickValid(candidates ...string) string {
	for _, s := range candidates {
		s = strings.TrimSpace(s)
		if !isPlaceholder(s) {
			return s
		}
	}
	return ""
}

func dedupeSegments(segments ...string) []string {
	out := make([]string, 0, len(segments))
	for _, s := range segments {
		s = strings.TrimSpace(s)
		if isPlaceholder(s) {
			continue
		}
		if len(out) > 0 && out[len(out)-1] == s {
			continue
		}
		out = append(out, s)
	}
	return out
}

func isPlaceholder(s string) bool {
	switch s {
	case "", "0", "Reserved", "内网IP", "localhost":
		return true
	default:
		return false
	}
}

type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		*f = 0
		return nil
	}
	if data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		*f = flexInt64(v)
		return nil
	}
	var v int64
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*f = flexInt64(v)
	return nil
}

type wireLookupResponse struct {
	Resolved *wireResolved `json:"resolved"`
}

type wireResolved struct {
	IP              string    `json:"ip"`
	Country         string    `json:"country"`
	CountryName     string    `json:"countryName"`
	CountryNameSnk  string    `json:"country_name"`
	Region          string    `json:"region"`
	RegionName      string    `json:"regionName"`
	RegionNameSnk   string    `json:"region_name"`
	City            string    `json:"city"`
	CityNameZh      string    `json:"cityNameZh"`
	CityNameZhSnk   string    `json:"city_name_zh"`
	SubdivisionCode string    `json:"subdivisionCode"`
	SubdivisionSnk  string    `json:"subdivision_code"`
	Timezone        string    `json:"timezone"`
	ASN             flexInt64 `json:"asn"`
	ASNOrg          string    `json:"asnOrg"`
	ASNOrgSnk       string    `json:"asn_org"`
	ISP             string    `json:"isp"`
	Source          string    `json:"source"`
	IsPrivate       bool      `json:"isPrivate"`
	IsPrivateSnk    bool      `json:"is_private"`
	IPScope         string    `json:"ipScope"`
	IPScopeSnk      string    `json:"ip_scope"`
}

func (w wireResolved) toResolved() Resolved {
	return Resolved{
		IP:              strings.TrimSpace(w.IP),
		Country:         strings.TrimSpace(w.Country),
		CountryName:     firstNonEmpty(w.CountryName, w.CountryNameSnk),
		Region:          strings.TrimSpace(w.Region),
		RegionName:      firstNonEmpty(w.RegionName, w.RegionNameSnk),
		City:            strings.TrimSpace(w.City),
		CityNameZh:      firstNonEmpty(w.CityNameZh, w.CityNameZhSnk),
		SubdivisionCode: firstNonEmpty(w.SubdivisionCode, w.SubdivisionSnk),
		Timezone:        strings.TrimSpace(w.Timezone),
		ASN:             int64(w.ASN),
		ASNOrg:          firstNonEmpty(w.ASNOrg, w.ASNOrgSnk),
		ISP:             strings.TrimSpace(w.ISP),
		Source:          strings.TrimSpace(w.Source),
		IsPrivate:       w.IsPrivate || w.IsPrivateSnk,
		IPScope:         firstNonEmpty(w.IPScope, w.IPScopeSnk),
	}
}

type wireStatusResponse struct {
	Service      string             `json:"service"`
	Version      string             `json:"version"`
	Sources      []wireSourceStatus `json:"sources"`
	QueriesTotal uint64             `json:"queries_total"`
	ErrorsTotal  uint64             `json:"errors_total"`
}

type wireSourceStatus struct {
	Name            string    `json:"name"`
	Format          string    `json:"format"`
	Edition         string    `json:"edition"`
	BuildEpoch      flexInt64 `json:"build_epoch"`
	BuildEpochCamel flexInt64 `json:"buildEpoch"`
	Loaded          bool      `json:"loaded"`
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
