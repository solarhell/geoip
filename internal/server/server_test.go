package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	geoipv1 "github.com/solarhell/geoip/gen/geoip/v1"
	"github.com/solarhell/geoip/gen/geoip/v1/geoipv1connect"
	"github.com/solarhell/geoip/internal/model"
	"github.com/solarhell/geoip/internal/provider"
	"github.com/solarhell/geoip/internal/resolver"
)

type fakeCityProvider struct{}

func (fakeCityProvider) Info() model.SourceInfo {
	return model.SourceInfo{Name: "maxmind_city", Format: "mmdb", Edition: "GeoLite2-City", BuildEpoch: 1798588800, Loaded: true}
}
func (fakeCityProvider) Close() error { return nil }
func (fakeCityProvider) Lookup(ip net.IP) (model.GeoRecord, bool, error) {
	switch ip.String() {
	case "8.8.8.8":
		return model.GeoRecord{
			IP: ip.String(), Country: "US", CountryName: "United States",
			Region: "California", RegionName: "California", City: "Mountain View",
			SubdivisionCode: "US-CA", Timezone: "America/Los_Angeles",
			Source: "maxmind_city", DBEdition: "GeoLite2-City", DBEpoch: 1798588800,
		}, true, nil
	case "114.114.114.114":
		return model.GeoRecord{
			IP: ip.String(), Country: "CN", CountryName: "China",
			Timezone: "Asia/Shanghai", Source: "maxmind_city",
		}, true, nil
	default:
		return model.GeoRecord{}, false, nil
	}
}

type fakeASNProvider struct{}

func (fakeASNProvider) Info() model.SourceInfo {
	return model.SourceInfo{Name: "maxmind_asn", Format: "mmdb", Edition: "GeoLite2-ASN", BuildEpoch: 1798588900, Loaded: true}
}
func (fakeASNProvider) Close() error { return nil }
func (fakeASNProvider) Lookup(ip net.IP) (model.GeoRecord, bool, error) {
	if ip.String() == "8.8.8.8" {
		return model.GeoRecord{IP: ip.String(), ASN: 15169, ASNOrg: "Google LLC"}, true, nil
	}
	return model.GeoRecord{}, false, nil
}

type fakeCNProvider struct{}

func (fakeCNProvider) Info() model.SourceInfo {
	return model.SourceInfo{Name: "ip2region", Format: "xdb", Edition: "ip2region-v4/v6", Loaded: true}
}
func (fakeCNProvider) Close() error { return nil }
func (fakeCNProvider) Lookup(ip net.IP) (model.GeoRecord, bool, error) {
	if ip.String() == "114.114.114.114" {
		return model.GeoRecord{
			IP: ip.String(), Country: "CN", Region: "江苏省", RegionName: "江苏省",
			City: "南京市", CityNameZh: "南京市", ISP: "电信", Timezone: "Asia/Shanghai",
		}, true, nil
	}
	return model.GeoRecord{}, false, nil
}

func TestConnectRPCAndConsumerContracts(t *testing.T) {
	res := resolver.New(provider.Set{
		City:      fakeCityProvider{},
		ASN:       fakeASNProvider{},
		IP2Region: fakeCNProvider{},
	}, nil)
	srv := New(res, Options{Version: "v2.0.0"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Standard ConnectRPC client
	connClient := connect.NewClient(connecthttp.NewTransport(http.DefaultClient, ts.URL))
	client := geoipv1connect.NewGeoIPServiceClient(connClient)

	resp, err := client.Lookup(context.Background(), &geoipv1.LookupRequest{Ip: "8.8.8.8"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetResolved().GetCountry() != "US" || resp.GetResolved().GetAsn() != 15169 || resp.GetResolved().GetIsPrivate() || resp.GetResolved().GetIpScope() != "public" {
		t.Fatalf("unexpected lookup: %+v", resp)
	}
	if _, err := client.Lookup(context.Background(), &geoipv1.LookupRequest{Ip: "bad-ip"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected invalid argument, got %v", err)
	}
	if _, err := client.Lookup(context.Background(), &geoipv1.LookupRequest{Ip: "1.1.1.1"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("expected not found, got %v", err)
	}

	// 2. Legacy optional field contract: sends {"ip":"8.8.8.8","include_sources":false} (unknown field ignored)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/geoip.v1.GeoIPService/Lookup", bytes.NewBufferString(`{"ip":"8.8.8.8","include_sources":false}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	httpResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(httpResp.Body)
	httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("legacy field lookup failed: status=%d body=%s", httpResp.StatusCode, body)
	}
	var mkResp struct {
		Resolved struct {
			Country         string `json:"country"`
			CountryName     string `json:"countryName"`
			SubdivisionCode string `json:"subdivisionCode"`
			ASN             string `json:"asn"`
			ASNOrg          string `json:"asnOrg"`
			ISP             string `json:"isp"`
		} `json:"resolved"`
	}
	if err := json.Unmarshal(body, &mkResp); err != nil {
		t.Fatalf("decode legacy field response: %v body=%s", err, body)
	}
	if mkResp.Resolved.Country != "US" || mkResp.Resolved.ASN != "15169" || mkResp.Resolved.SubdivisionCode != "US-CA" {
		t.Fatalf("unexpected legacy field resolved: %+v", mkResp.Resolved)
	}

	// 3. CN + private IP protojson camelCase fields
	reqCN, _ := http.NewRequest(http.MethodPost, ts.URL+"/geoip.v1.GeoIPService/Lookup", bytes.NewBufferString(`{"ip":"114.114.114.114"}`))
	reqCN.Header.Set("Content-Type", "application/json")
	reqCN.Header.Set("Connect-Protocol-Version", "1")
	respCN, err := http.DefaultClient.Do(reqCN)
	if err != nil {
		t.Fatal(err)
	}
	bodyCN, _ := io.ReadAll(respCN.Body)
	respCN.Body.Close()
	if respCN.StatusCode != http.StatusOK || !strings.Contains(string(bodyCN), `"regionName":"江苏省"`) || !strings.Contains(string(bodyCN), `"cityNameZh":"南京市"`) {
		t.Fatalf("unexpected CN response: status=%d body=%s", respCN.StatusCode, bodyCN)
	}

	reqPriv, _ := http.NewRequest(http.MethodPost, ts.URL+"/geoip.v1.GeoIPService/Lookup", bytes.NewBufferString(`{"ip":"10.0.0.8"}`))
	reqPriv.Header.Set("Content-Type", "application/json")
	reqPriv.Header.Set("Connect-Protocol-Version", "1")
	respPriv, err := http.DefaultClient.Do(reqPriv)
	if err != nil {
		t.Fatal(err)
	}
	bodyPriv, _ := io.ReadAll(respPriv.Body)
	respPriv.Body.Close()
	if respPriv.StatusCode != http.StatusOK || !strings.Contains(string(bodyPriv), `"isPrivate":true`) || !strings.Contains(string(bodyPriv), `"ipScope":"private"`) {
		t.Fatalf("unexpected private response: status=%d body=%s", respPriv.StatusCode, bodyPriv)
	}

	// 4. /healthz + /status contract (snake_case build_epoch)
	hr, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	hBody, _ := io.ReadAll(hr.Body)
	hr.Body.Close()
	if hr.StatusCode != http.StatusOK || !strings.Contains(string(hBody), `"status":"ok"`) {
		t.Fatalf("unexpected healthz: status=%d body=%s", hr.StatusCode, hBody)
	}

	sr, err := http.Get(ts.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	sBody, _ := io.ReadAll(sr.Body)
	sr.Body.Close()
	var st struct {
		Service string `json:"service"`
		Sources []struct {
			Name       string `json:"name"`
			Loaded     bool   `json:"loaded"`
			BuildEpoch int64  `json:"build_epoch"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(sBody, &st); err != nil {
		t.Fatalf("decode status: %v body=%s", err, sBody)
	}
	if st.Service != "geoipd" || len(st.Sources) != 3 {
		t.Fatalf("unexpected status: %+v", st)
	}
	foundCity, foundASN := false, false
	for _, src := range st.Sources {
		if src.Name == "maxmind_city" && src.Loaded && src.BuildEpoch == 1798588800 {
			foundCity = true
		}
		if src.Name == "maxmind_asn" && src.Loaded && src.BuildEpoch == 1798588900 {
			foundASN = true
		}
	}
	if !foundCity || !foundASN {
		t.Fatalf("required sources missing in /status: %s", sBody)
	}

	// 5. /metrics output
	mr, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	mBody, _ := io.ReadAll(mr.Body)
	mr.Body.Close()
	metrics := string(mBody)
	for _, want := range []string{
		"geoip_queries_total ",
		`geoip_source_loaded{source="maxmind_city"} 1`,
		`geoip_source_loaded{source="maxmind_country"} 0`,
		`geoip_db_build_epoch{source="maxmind_city",edition="GeoLite2-City"} 1798588800`,
	} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("metrics missing %q:\n%s", want, metrics)
		}
	}
}

func TestHealthzDegradedAndObservabilityOnlyHandler(t *testing.T) {
	emptyRes := resolver.New(provider.Set{}, nil)
	srv := New(emptyRes, Options{Version: "v2.0.0"})
	obs := httptest.NewServer(srv.ObservabilityHandler())
	defer obs.Close()

	hr, err := http.Get(obs.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	hr.Body.Close()
	if hr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when 0 sources loaded, got %d", hr.StatusCode)
	}

	// Lookup must not be exposed on metrics/observability listener.
	lr, err := http.Post(obs.URL+"/geoip.v1.GeoIPService/Lookup", "application/json", bytes.NewBufferString(`{"ip":"8.8.8.8"}`))
	if err != nil {
		t.Fatal(err)
	}
	lr.Body.Close()
	if lr.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for Lookup on ObservabilityHandler, got %d", lr.StatusCode)
	}
}

func TestCallerPurposeObservabilityAndCardinalityCap(t *testing.T) {
	fixedNow := time.Unix(1798600000, 0)
	res := resolver.New(provider.Set{City: fakeCityProvider{}}, nil)
	srv := New(res, Options{
		Version: "v2.1.0",
		Now:     func() time.Time { return fixedNow },
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doLookup := func(ip, caller, purpose string) int {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/geoip.v1.GeoIPService/Lookup", bytes.NewBufferString(`{"ip":"`+ip+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")
		if caller != "" {
			req.Header.Set(HeaderCaller, caller)
		}
		if purpose != "" {
			req.Header.Set(HeaderPurpose, purpose)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}

	if code := doLookup("8.8.8.8", "Auth-Service", "Login_Audit"); code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if code := doLookup("1.1.1.1", "web-backend", "login_session"); code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", code)
	}
	if code := doLookup("bad-ip", "bad caller/with space", strings.Repeat("x", 40)); code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", code)
	}

	// Verify /status callers slice
	sr, err := http.Get(ts.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	sBody, _ := io.ReadAll(sr.Body)
	sr.Body.Close()
	var st StatusResponse
	if err := json.Unmarshal(sBody, &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if len(st.Callers) != 3 {
		t.Fatalf("expected 3 callers, got %+v", st.Callers)
	}
	if st.Callers[0].Caller != "auth-service" || st.Callers[0].Purpose != "login_audit" || st.Callers[0].Queries != 1 || st.Callers[0].Errors != 0 {
		t.Fatalf("unexpected auth caller stat: %+v", st.Callers[0])
	}
	if st.Callers[1].Caller != "unknown" || st.Callers[1].Purpose != "unknown" || st.Callers[1].Errors != 1 || st.Callers[1].LastSeenUnix != 1798600000 {
		t.Fatalf("unexpected unknown caller stat: %+v", st.Callers[1])
	}
	if st.Callers[2].Caller != "web-backend" || st.Callers[2].Purpose != "login_session" || st.Callers[2].Errors != 1 {
		t.Fatalf("unexpected backend caller stat: %+v", st.Callers[2])
	}

	// Verify /metrics labels
	mr, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	mBody, _ := io.ReadAll(mr.Body)
	mr.Body.Close()
	metrics := string(mBody)
	for _, want := range []string{
		`geoip_caller_queries_total{caller="auth-service",purpose="login_audit"} 1`,
		`geoip_caller_queries_total{caller="web-backend",purpose="login_session"} 1`,
		`geoip_caller_queries_total{caller="unknown",purpose="unknown"} 1`,
		`geoip_caller_errors_total{caller="web-backend",purpose="login_session",code="not_found"} 1`,
		`geoip_caller_errors_total{caller="unknown",purpose="unknown",code="invalid_argument"} 1`,
	} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("metrics missing %q:\n%s", want, metrics)
		}
	}

	// Verify cardinality cap folds overflow into other/other
	for i := range maxCallerPairs + 10 {
		doLookup("8.8.8.8", "svc-"+strconv.Itoa(i), "op")
	}
	callers, _ := srv.callers.snapshot()
	if len(callers) > maxCallerPairs+1 {
		t.Fatalf("cardinality cap exceeded: len=%d", len(callers))
	}
	var otherCount uint64
	for _, c := range callers {
		if c.Caller == "other" && c.Purpose == "other" {
			otherCount = c.Queries
		}
	}
	if otherCount == 0 {
		t.Fatalf("expected overflow folded into other/other, got %+v", callers)
	}
}

func TestLookupErrorRateLimitedLogging(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	now := time.Unix(1798600000, 0)

	res := resolver.New(provider.Set{City: fakeCityProvider{}}, nil)
	srv := New(res, Options{
		Version:          "v1.2.0",
		Logger:           logger,
		Now:              func() time.Time { return now },
		ErrorLogInterval: time.Minute,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doLookup := func(ip string) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/geoip.v1.GeoIPService/Lookup", bytes.NewBufferString(`{"ip":"`+ip+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")
		req.Header.Set(HeaderCaller, "auth-service")
		req.Header.Set(HeaderPurpose, "account_profile")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
	}

	// not_found should not emit WARN logs.
	doLookup("1.1.1.1")
	if buf.Len() != 0 {
		t.Fatalf("expected no WARN for not_found, got %s", buf.String())
	}

	// invalid_argument emits once immediately, suppresses within window, and never logs raw input.
	doLookup("secret-bad-ip-123")
	now = now.Add(10 * time.Second)
	doLookup("secret-bad-ip-456")
	doLookup("secret-bad-ip-789")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 WARN line within interval, got %d:\n%s", len(lines), buf.String())
	}
	if strings.Contains(buf.String(), "secret-bad-ip") {
		t.Fatalf("log leaked raw caller IP input:\n%s", buf.String())
	}
	if !strings.Contains(lines[0], `"caller":"auth-service"`) || !strings.Contains(lines[0], `"code":"invalid_argument"`) || !strings.Contains(lines[0], `"suppressed":0`) {
		t.Fatalf("unexpected first WARN line: %s", lines[0])
	}

	// Next error after interval emits with suppressed=2.
	now = now.Add(55 * time.Second)
	doLookup("secret-bad-ip-999")
	lines = strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 WARN lines after interval, got %d:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[1], `"suppressed":2`) {
		t.Fatalf("expected suppressed=2 on second WARN line: %s", lines[1])
	}
}
