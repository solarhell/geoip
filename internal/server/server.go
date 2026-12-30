package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"

	geoipv1 "github.com/solarhell/geoip/gen/geoip/v1"
	"github.com/solarhell/geoip/gen/geoip/v1/geoipv1connect"
	"github.com/solarhell/geoip/internal/geosync"
	"github.com/solarhell/geoip/internal/model"
	"github.com/solarhell/geoip/internal/resolver"
)

const (
	// HeaderCaller identifies the calling service (e.g. "auth-service", "api-gateway").
	HeaderCaller = "X-GeoIP-Caller"
	// HeaderPurpose identifies the bounded use case (e.g. "login_audit", "login_session").
	HeaderPurpose = "X-GeoIP-Purpose"

	maxCallerLabelLen       = 32
	maxCallerPairs          = 64
	defaultErrorLogInterval = time.Minute
	labelUnknown            = "unknown"
	labelOther              = "other"
)

type callerKey struct {
	Caller  string
	Purpose string
}

type callerMetaCtxKey struct{}

type callerEntry struct {
	Queries      uint64
	Errors       uint64
	ErrorsByCode map[string]uint64
	LastSeenUnix int64
}

type callerErrorMetric struct {
	Caller  string
	Purpose string
	Code    string
	Count   uint64
}

type callerTracker struct {
	mu      sync.Mutex
	entries map[callerKey]*callerEntry
}

func newCallerTracker() *callerTracker {
	return &callerTracker{entries: make(map[callerKey]*callerEntry)}
}

func (t *callerTracker) record(key callerKey, errCode string, nowUnix int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ent, ok := t.entries[key]
	if !ok {
		if len(t.entries) >= maxCallerPairs {
			key = callerKey{Caller: labelOther, Purpose: labelOther}
			ent, ok = t.entries[key]
		}
		if !ok {
			ent = &callerEntry{ErrorsByCode: make(map[string]uint64)}
			t.entries[key] = ent
		}
	}
	ent.Queries++
	if nowUnix > ent.LastSeenUnix {
		ent.LastSeenUnix = nowUnix
	}
	if errCode != "" {
		ent.Errors++
		ent.ErrorsByCode[errCode]++
	}
}

func (t *callerTracker) snapshot() ([]CallerStats, []callerErrorMetric) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) == 0 {
		return nil, nil
	}
	stats := make([]CallerStats, 0, len(t.entries))
	var errMetrics []callerErrorMetric
	for k, ent := range t.entries {
		stats = append(stats, CallerStats{
			Caller:       k.Caller,
			Purpose:      k.Purpose,
			Queries:      ent.Queries,
			Errors:       ent.Errors,
			LastSeenUnix: ent.LastSeenUnix,
		})
		for code, count := range ent.ErrorsByCode {
			errMetrics = append(errMetrics, callerErrorMetric{
				Caller:  k.Caller,
				Purpose: k.Purpose,
				Code:    code,
				Count:   count,
			})
		}
	}
	slices.SortFunc(stats, func(a, b CallerStats) int {
		if c := cmp.Compare(a.Caller, b.Caller); c != 0 {
			return c
		}
		return cmp.Compare(a.Purpose, b.Purpose)
	})
	slices.SortFunc(errMetrics, func(a, b callerErrorMetric) int {
		if c := cmp.Compare(a.Caller, b.Caller); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Purpose, b.Purpose); c != 0 {
			return c
		}
		return cmp.Compare(a.Code, b.Code)
	})
	return stats, errMetrics
}

func sanitizeLabel(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || len(s) > maxCallerLabelLen {
		return labelUnknown
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return labelUnknown
	}
	return s
}

func withCallerMeta(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := callerKey{
			Caller:  sanitizeLabel(r.Header.Get(HeaderCaller)),
			Purpose: sanitizeLabel(r.Header.Get(HeaderPurpose)),
		}
		ctx := context.WithValue(r.Context(), callerMetaCtxKey{}, key)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func callerFromContext(ctx context.Context) callerKey {
	if key, ok := ctx.Value(callerMetaCtxKey{}).(callerKey); ok {
		return key
	}
	return callerKey{Caller: labelUnknown, Purpose: labelUnknown}
}

type errorLogKey struct {
	Caller  string
	Purpose string
	Code    string
}

type errorLogState struct {
	lastEmit   time.Time
	suppressed uint64
}

type errorLogLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	entries  map[errorLogKey]*errorLogState
}

func newErrorLogLimiter(interval time.Duration) *errorLogLimiter {
	if interval <= 0 {
		interval = defaultErrorLogInterval
	}
	return &errorLogLimiter{
		interval: interval,
		entries:  make(map[errorLogKey]*errorLogState),
	}
}

func (l *errorLogLimiter) allow(key errorLogKey, now time.Time) (bool, uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.entries[key]
	if !ok {
		if len(l.entries) >= maxCallerPairs {
			key = errorLogKey{Caller: labelOther, Purpose: labelOther, Code: key.Code}
			st, ok = l.entries[key]
		}
		if !ok {
			st = &errorLogState{}
			l.entries[key] = st
		}
	}
	if !st.lastEmit.IsZero() && now.Sub(st.lastEmit) < l.interval {
		st.suppressed++
		return false, 0
	}
	st.lastEmit = now
	dropped := st.suppressed
	st.suppressed = 0
	return true, dropped
}

type Server struct {
	res      *resolver.Resolver
	sync     *geosync.Syncer
	version  string
	log      *slog.Logger
	now      func() time.Time
	queries  atomic.Uint64
	errors   atomic.Uint64
	callers  *callerTracker
	errLimit *errorLogLimiter
}

type Options struct {
	Sync             *geosync.Syncer
	Version          string
	Logger           *slog.Logger
	Now              func() time.Time
	ErrorLogInterval time.Duration
}

type HealthResponse struct {
	Status        string `json:"status"`
	Service       string `json:"service"`
	Version       string `json:"version"`
	SourcesLoaded int    `json:"sources_loaded"`
}

type CallerStats struct {
	Caller       string `json:"caller"`
	Purpose      string `json:"purpose"`
	Queries      uint64 `json:"queries"`
	Errors       uint64 `json:"errors"`
	LastSeenUnix int64  `json:"last_seen_unix"`
}

type StatusResponse struct {
	Service      string             `json:"service"`
	Version      string             `json:"version"`
	Sources      []model.SourceInfo `json:"sources"`
	QueriesTotal uint64             `json:"queries_total"`
	ErrorsTotal  uint64             `json:"errors_total"`
	Callers      []CallerStats      `json:"callers,omitempty"`
	Sync         *geosync.Status    `json:"sync,omitempty"`
}

func New(res *resolver.Resolver, opts Options) *Server {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	ver := strings.TrimSpace(opts.Version)
	if ver == "" {
		ver = "dev"
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Server{
		res:      res,
		sync:     opts.Sync,
		version:  ver,
		log:      log,
		now:      nowFn,
		callers:  newCallerTracker(),
		errLimit: newErrorLogLimiter(opts.ErrorLogInterval),
	}
}

// Handler returns the main HTTP/h2c handler serving ConnectRPC Lookup plus
// /healthz, /status and /metrics (mounted on the primary UDS/TCP listener).
func (s *Server) Handler() http.Handler {
	connSrv := connect.NewServer()
	geoipv1connect.RegisterGeoIPServiceHandler(connSrv, s)
	connMux := http.NewServeMux()
	connecthttp.Mount(connMux, connSrv,
		connecthttp.WithGRPC(),
		connecthttp.WithGRPCWeb(),
		connecthttp.WithProtoJSON(),
		connecthttp.WithReadMaxBytes(1<<20),
	)
	mux := http.NewServeMux()
	mux.Handle("/", withCallerMeta(connMux))
	s.registerObservability(mux)
	return h2c.NewHandler(mux, &http2.Server{})
}

// ObservabilityHandler returns a read-only HTTP handler exposing only /healthz,
// /status and /metrics for the dedicated loopback metrics listener.
func (s *Server) ObservabilityHandler() http.Handler {
	mux := http.NewServeMux()
	s.registerObservability(mux)
	return mux
}

func (s *Server) registerObservability(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /status", s.handleStatus)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	loaded := s.res.LoadedCount()
	resp := HealthResponse{
		Status:        "ok",
		Service:       "geoipd",
		Version:       s.version,
		SourcesLoaded: loaded,
	}
	if loaded == 0 {
		resp.Status = "degraded"
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	callers, _ := s.callers.snapshot()
	resp := StatusResponse{
		Service:      "geoipd",
		Version:      s.version,
		Sources:      s.res.Sources(),
		QueriesTotal: s.queries.Load(),
		ErrorsTotal:  s.errors.Load(),
		Callers:      callers,
	}
	if s.sync != nil {
		st := s.sync.Status()
		resp.Sync = &st
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	var b strings.Builder
	fmt.Fprintf(&b, "# TYPE geoip_queries_total counter\ngeoip_queries_total %d\n", s.queries.Load())
	fmt.Fprintf(&b, "# TYPE geoip_errors_total counter\ngeoip_errors_total %d\n", s.errors.Load())

	callers, errMetrics := s.callers.snapshot()
	if len(callers) > 0 {
		b.WriteString("# TYPE geoip_caller_queries_total counter\n")
		for _, c := range callers {
			fmt.Fprintf(&b, "geoip_caller_queries_total{caller=%q,purpose=%q} %d\n", c.Caller, c.Purpose, c.Queries)
		}
	}
	if len(errMetrics) > 0 {
		b.WriteString("# TYPE geoip_caller_errors_total counter\n")
		for _, e := range errMetrics {
			fmt.Fprintf(&b, "geoip_caller_errors_total{caller=%q,purpose=%q,code=%q} %d\n", e.Caller, e.Purpose, e.Code, e.Count)
		}
	}

	sources := s.res.Sources()
	loadedByName := make(map[string]model.SourceInfo, len(sources))
	for _, src := range sources {
		loadedByName[src.Name] = src
	}

	b.WriteString("# TYPE geoip_source_loaded gauge\n")
	for _, name := range []string{"maxmind_city", "maxmind_country", "maxmind_asn", "ip2region"} {
		val := 0
		if src, ok := loadedByName[name]; ok && src.Loaded {
			val = 1
		}
		fmt.Fprintf(&b, "geoip_source_loaded{source=%q} %d\n", name, val)
	}

	b.WriteString("# TYPE geoip_db_build_epoch gauge\n")
	for _, src := range sources {
		if !src.Loaded || src.BuildEpoch <= 0 {
			continue
		}
		fmt.Fprintf(&b, "geoip_db_build_epoch{source=%q,edition=%q} %d\n", src.Name, src.Edition, src.BuildEpoch)
	}

	if s.sync != nil {
		st := s.sync.Status()
		fmt.Fprintf(&b, "# TYPE geoip_sync_last_success_timestamp_seconds gauge\ngeoip_sync_last_success_timestamp_seconds %d\n", st.LastSuccessUnix)
		fmt.Fprintf(&b, "# TYPE geoip_sync_consecutive_failures gauge\ngeoip_sync_consecutive_failures %d\n", st.ConsecutiveFailures)
		if st.Revision != "" {
			fmt.Fprintf(&b, "# TYPE geoip_sync_revision_info gauge\ngeoip_sync_revision_info{bucket=%q,revision=%q} 1\n", st.Bucket, st.Revision)
		}
	}
	_, _ = w.Write([]byte(b.String()))
}

func mapErr(err error) (error, string) {
	switch {
	case errors.Is(err, resolver.ErrInvalidIP):
		return connect.NewError(connect.CodeInvalidArgument, err.Error()), "invalid_argument"
	case errors.Is(err, resolver.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err.Error()), "not_found"
	default:
		return connect.NewError(connect.CodeInternal, err.Error()), "internal"
	}
}

func (s *Server) logLookupError(meta callerKey, code, reason string, now time.Time) {
	if code != "internal" && code != "invalid_argument" {
		return
	}
	allow, suppressed := s.errLimit.allow(errorLogKey{
		Caller:  meta.Caller,
		Purpose: meta.Purpose,
		Code:    code,
	}, now)
	if !allow {
		return
	}
	s.log.Warn("geoip lookup failed",
		"caller", meta.Caller,
		"purpose", meta.Purpose,
		"code", code,
		"reason", reason,
		"suppressed", suppressed,
	)
}

func (s *Server) Lookup(ctx context.Context, req *geoipv1.LookupRequest) (*geoipv1.LookupResponse, error) {
	meta := callerFromContext(ctx)
	now := s.now()
	nowUnix := now.Unix()
	s.queries.Add(1)
	if strings.TrimSpace(req.GetIp()) == "" {
		s.errors.Add(1)
		s.callers.record(meta, "invalid_argument", nowUnix)
		s.logLookupError(meta, "invalid_argument", "ip is required", now)
		return nil, connect.NewError(connect.CodeInvalidArgument, "ip is required")
	}
	resp, err := s.res.Lookup(req.GetIp())
	if err != nil {
		s.errors.Add(1)
		connErr, code := mapErr(err)
		s.callers.record(meta, code, nowUnix)
		reason := err.Error()
		if code == "invalid_argument" {
			// Avoid logging raw caller-supplied IP strings (PII / unbounded input).
			reason = resolver.ErrInvalidIP.Error()
		}
		s.logLookupError(meta, code, reason, now)
		return nil, connErr
	}
	s.callers.record(meta, "", nowUnix)
	return resp, nil
}
