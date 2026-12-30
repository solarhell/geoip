package geoipclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	geoipclient "github.com/solarhell/geoip/sdks/go"
)

func TestValidationAndNilSafety(t *testing.T) {
	if c, err := geoipclient.New(geoipclient.Config{}); err != nil || c != nil {
		t.Fatalf("empty endpoint should return (nil, nil), got (%v, %v)", c, err)
	}
	var nilClient *geoipclient.Client
	if res, ok := nilClient.Lookup(context.Background(), "8.8.8.8"); ok || res != (geoipclient.Resolved{}) {
		t.Fatalf("nil lookup should fail-open, got (%+v, %v)", res, ok)
	}
	nilClient.Close()

	badCases := []geoipclient.Config{
		{Endpoint: "http://127.0.0.1:8089", Purpose: "login"},
		{Endpoint: "http://127.0.0.1:8089", Caller: "svc"},
		{Endpoint: "http://127.0.0.1:8089", Caller: "bad caller", Purpose: "login"},
		{Endpoint: "http://127.0.0.1:8089", Caller: "svc", Purpose: "a/b"},
		{Endpoint: "ftp://127.0.0.1:8089", Caller: "svc", Purpose: "login"},
		{Endpoint: "https://u:p@127.0.0.1:8089", Caller: "svc", Purpose: "login"},
		{Endpoint: "http://127.0.0.1:8089?x=1", Caller: "svc", Purpose: "login"},
		{Endpoint: "unix://", Caller: "svc", Purpose: "login"},
		{Endpoint: "http://127.0.0.1:8089", Caller: "svc", Purpose: "login", Timeout: -1},
	}
	for i, cfg := range badCases {
		if _, err := geoipclient.New(cfg); err == nil {
			t.Fatalf("case %d: expected error for %+v", i, cfg)
		}
	}
}

func TestLookupHeadersCacheAndWithPurpose(t *testing.T) {
	var hits atomic.Int32
	var gotCaller, gotPurpose atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCaller.Store(r.Header.Get(geoipclient.HeaderCaller))
		gotPurpose.Store(r.Header.Get(geoipclient.HeaderPurpose))

		if r.URL.Path == "/healthz" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if r.URL.Path == "/status" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"service":"geoipd","version":"v1.1.0","sources":[{"name":"maxmind_city","loaded":true,"build_epoch":1798588800}]}`))
			return
		}
		hits.Add(1)
		var req struct {
			IP string `json:"ip"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.IP {
		case "8.8.8.8":
			_, _ = w.Write([]byte(`{"resolved":{"ip":"8.8.8.8","country":"US","countryName":"United States","regionName":"California","city":"Mountain View","asn":"15169","asnOrg":"Google LLC","ipScope":"public"}}`))
		case "10.0.0.5":
			_, _ = w.Write([]byte(`{"resolved":{"ip":"10.0.0.5","isPrivate":true,"ipScope":"private"}}`))
		case "1.1.1.1":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	now := time.Unix(1798600000, 0)
	c, err := geoipclient.New(geoipclient.Config{
		Endpoint:         srv.URL,
		Caller:           "Auth-Service",
		Purpose:          "Login_Audit",
		CacheSize:        2,
		CacheTTL:         5 * time.Minute,
		NotFoundCacheTTL: time.Minute,
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	res, ok := c.Lookup(context.Background(), "8.8.8.8")
	if !ok || res.Country != "US" || res.ASN != 15169 || res.ASNOrg != "Google LLC" {
		t.Fatalf("unexpected resolved: %+v ok=%v", res, ok)
	}
	if gotCaller.Load() != "auth-service" || gotPurpose.Load() != "login_audit" {
		t.Fatalf("unexpected headers: caller=%v purpose=%v", gotCaller.Load(), gotPurpose.Load())
	}

	if _, ok := c.Lookup(context.Background(), "::ffff:8.8.8.8"); !ok || hits.Load() != 1 {
		t.Fatalf("expected cache hit for mapped IPv4, hits=%d", hits.Load())
	}

	riskClient, err := c.WithPurpose("risk_check")
	if err != nil {
		t.Fatal(err)
	}
	priv, ok := riskClient.Lookup(context.Background(), "10.0.0.5")
	if !ok || !priv.IsPrivate || priv.IPScope != "private" {
		t.Fatalf("unexpected private result: %+v ok=%v", priv, ok)
	}
	if gotPurpose.Load() != "risk_check" {
		t.Fatalf("expected purpose=risk_check, got %v", gotPurpose.Load())
	}

	if _, ok := c.Lookup(context.Background(), "1.1.1.1"); ok {
		t.Fatal("expected not found")
	}
	beforeHits := hits.Load()
	if _, ok := c.Lookup(context.Background(), "1.1.1.1"); ok || hits.Load() != beforeHits {
		t.Fatalf("expected cached not-found, hits=%d before=%d", hits.Load(), beforeHits)
	}
	now = now.Add(2 * time.Minute)
	if _, ok := c.Lookup(context.Background(), "1.1.1.1"); ok || hits.Load() != beforeHits+1 {
		t.Fatalf("expected expired not-found to re-query, hits=%d", hits.Load())
	}

	beforeHits = hits.Load()
	_, _ = c.Lookup(context.Background(), "2.2.2.2")
	_, _ = c.Lookup(context.Background(), "2.2.2.2")
	if hits.Load() != beforeHits+2 {
		t.Fatalf("expected 5xx not to be cached, hits=%d before=%d", hits.Load(), beforeHits)
	}

	st, err := c.Status(context.Background())
	if err != nil || st.Service != "geoipd" || len(st.Sources) != 1 || st.Sources[0].BuildEpoch != 1798588800 {
		t.Fatalf("unexpected status: %+v err=%v", st, err)
	}
}

func TestUnixDomainSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "geoipd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(geoipclient.HeaderCaller) != "web-backend" || r.Header.Get(geoipclient.HeaderPurpose) != "login_session" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resolved":{"ip":"114.114.114.114","country":"CN","regionName":"江苏省","cityNameZh":"南京市"}}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	c, err := geoipclient.New(geoipclient.Config{
		Endpoint: "unix://" + sock,
		Caller:   "web-backend",
		Purpose:  "login_session",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	res, ok := c.Lookup(context.Background(), "114.114.114.114")
	if !ok {
		t.Fatal("expected UDS lookup success")
	}
	if got := geoipclient.FormatLocation(res); got != "江苏省 南京市" {
		t.Fatalf("FormatLocation = %q, want 江苏省 南京市", got)
	}
}

func TestFormatLocation(t *testing.T) {
	cases := []struct {
		in   geoipclient.Resolved
		want string
	}{
		{geoipclient.Resolved{Country: "CN", RegionName: "浙江省", CityNameZh: "杭州市"}, "浙江省 杭州市"},
		{geoipclient.Resolved{Country: "CN", RegionName: "北京市", CityNameZh: "北京市"}, "北京市"},
		{geoipclient.Resolved{Country: "CN"}, "中国"},
		{geoipclient.Resolved{Country: "US", CountryName: "United States", RegionName: "California", City: "Mountain View"}, "United States California Mountain View"},
		{geoipclient.Resolved{Country: "US", IsPrivate: true}, ""},
	}
	for _, tc := range cases {
		if got := geoipclient.FormatLocation(tc.in); got != tc.want {
			t.Fatalf("FormatLocation(%+v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRateLimitOnError(t *testing.T) {
	if got := geoipclient.RateLimitOnError(time.Minute, nil); got != nil {
		t.Fatal("expected nil callback for nil fn")
	}

	now := time.Unix(1798600000, 0)
	type event struct {
		op         string
		suppressed uint64
	}
	var events []event
	cb := geoipclient.RateLimitOnErrorWithClock(time.Minute, func() time.Time { return now }, func(_ context.Context, op string, _ error, suppressed uint64) {
		events = append(events, event{op: op, suppressed: suppressed})
	})

	errBoom := errors.New("boom")
	cb(context.Background(), "lookup", errBoom)
	now = now.Add(10 * time.Second)
	cb(context.Background(), "lookup", errBoom)
	cb(context.Background(), "lookup", errBoom)
	now = now.Add(49 * time.Second)
	cb(context.Background(), "lookup", errBoom)
	if len(events) != 1 || events[0].suppressed != 0 {
		t.Fatalf("expected 1 emission within window, got %+v", events)
	}

	now = now.Add(2 * time.Second)
	cb(context.Background(), "status", errBoom)
	if len(events) != 2 || events[1].op != "status" || events[1].suppressed != 3 {
		t.Fatalf("expected 2nd emission with suppressed=3, got %+v", events)
	}
}
