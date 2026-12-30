package resolver

import (
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/solarhell/geoip/internal/model"
	"github.com/solarhell/geoip/internal/provider"
)

type fakeProvider struct {
	info   model.SourceInfo
	rec    model.GeoRecord
	ok     bool
	calls  *atomic.Int64
	closed *atomic.Bool
}

func (f fakeProvider) Info() model.SourceInfo { return f.info }
func (f fakeProvider) Close() error {
	if f.closed != nil {
		f.closed.Store(true)
	}
	return nil
}
func (f fakeProvider) Lookup(net.IP) (model.GeoRecord, bool, error) {
	if f.calls != nil {
		f.calls.Add(1)
	}
	return f.rec, f.ok, nil
}

func TestResolveNonCNMergesCityAndASNSkipsIP2Region(t *testing.T) {
	var ip2Calls atomic.Int64
	r := New(provider.Set{
		City: fakeProvider{
			info: model.SourceInfo{Name: "maxmind_city", Format: "mmdb", Edition: "GeoLite2-City", BuildEpoch: 1700000000, Loaded: true},
			rec: model.GeoRecord{
				Country: "US", CountryName: "United States", Region: "California", RegionName: "California",
				City: "Los Angeles", SubdivisionCode: "US-CA", Timezone: "America/Los_Angeles",
				Latitude: 34.0, Longitude: -118.0, AccuracyRadius: 20,
				Source: "maxmind_city", DBEdition: "GeoLite2-City", DBEpoch: 1700000000,
			},
			ok: true,
		},
		ASN: fakeProvider{
			info: model.SourceInfo{Name: "maxmind_asn", Format: "mmdb", Edition: "GeoLite2-ASN", Loaded: true},
			rec:  model.GeoRecord{ASN: 15169, ASNOrg: "Google LLC"},
			ok:   true,
		},
		IP2Region: fakeProvider{
			info:  model.SourceInfo{Name: "ip2region", Format: "xdb", Loaded: true},
			rec:   model.GeoRecord{Country: "US", City: "ShouldNotBeUsed"},
			ok:    true,
			calls: &ip2Calls,
		},
	}, nil)

	resp, err := r.Lookup("8.8.8.8")
	if err != nil {
		t.Fatal(err)
	}
	got := resp.GetResolved()
	if got.GetCountry() != "US" || got.GetCity() != "Los Angeles" || got.GetSubdivisionCode() != "US-CA" {
		t.Fatalf("unexpected resolved: %+v", got)
	}
	if got.GetAsn() != 15169 || got.GetAsnOrg() != "Google LLC" || got.GetIsp() != "Google LLC" {
		t.Fatalf("expected ASN/ISP populated: %+v", got)
	}
	if got.GetIsPrivate() || got.GetIpScope() != ScopePublic {
		t.Fatalf("expected public scope: %+v", got)
	}
	if ip2Calls.Load() != 0 {
		t.Fatalf("ip2region should not be queried for non-CN IP, got %d calls", ip2Calls.Load())
	}
}

func TestResolveCNAppliesIP2RegionSupplement(t *testing.T) {
	r := New(provider.Set{
		City: fakeProvider{
			info: model.SourceInfo{Name: "maxmind_city", Format: "mmdb", Edition: "GeoLite2-City", Loaded: true},
			rec:  model.GeoRecord{Country: "CN", CountryName: "China", Region: "Zhejiang", City: "Hangzhou", Timezone: "Asia/Shanghai", Source: "maxmind_city"},
			ok:   true,
		},
		ASN: fakeProvider{
			info: model.SourceInfo{Name: "maxmind_asn", Format: "mmdb", Loaded: true},
			rec:  model.GeoRecord{ASN: 4134, ASNOrg: "Chinanet"},
			ok:   true,
		},
		IP2Region: fakeProvider{
			info: model.SourceInfo{Name: "ip2region", Format: "xdb", Loaded: true},
			rec:  model.GeoRecord{Country: "CN", Region: "浙江省", RegionName: "浙江省", City: "杭州市", CityNameZh: "杭州市", ISP: "电信", Timezone: "Asia/Shanghai"},
			ok:   true,
		},
	}, nil)

	resp, err := r.Lookup("114.114.114.114")
	if err != nil {
		t.Fatal(err)
	}
	got := resp.GetResolved()
	if got.GetCountry() != "CN" || got.GetRegionName() != "浙江省" || got.GetCity() != "杭州市" || got.GetCityNameZh() != "杭州市" || got.GetIsp() != "电信" {
		t.Fatalf("unexpected CN resolved: %+v", got)
	}
	if got.GetAsn() != 4134 || got.GetTimezone() != "Asia/Shanghai" {
		t.Fatalf("unexpected CN asn/tz: %+v", got)
	}
}

func TestResolveFallbacksWhenCityMisses(t *testing.T) {
	r := New(provider.Set{
		Country: fakeProvider{
			info: model.SourceInfo{Name: "maxmind_country", Format: "mmdb", Edition: "GeoLite2-Country", Loaded: true},
			rec:  model.GeoRecord{Country: "JP", CountryName: "Japan", Source: "maxmind_country", DBEdition: "GeoLite2-Country"},
			ok:   true,
		},
	}, nil)
	resp, err := r.Lookup("203.0.113.1")
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetResolved().GetCountry() != "JP" || resp.GetResolved().GetSource() != "maxmind_country" {
		t.Fatalf("unexpected country fallback: %+v", resp.GetResolved())
	}

	// Complete MaxMind miss falls back to ip2region.
	r2 := New(provider.Set{
		IP2Region: fakeProvider{
			info: model.SourceInfo{Name: "ip2region", Format: "xdb", Loaded: true},
			rec:  model.GeoRecord{Country: "CN", CountryName: "中国", Region: "北京市", City: "北京市", ISP: "联通", Timezone: "Asia/Shanghai", Source: "ip2region"},
			ok:   true,
		},
	}, nil)
	resp2, err := r2.Lookup("203.0.113.2")
	if err != nil {
		t.Fatal(err)
	}
	if resp2.GetResolved().GetCountry() != "CN" || resp2.GetResolved().GetTimezone() != "Asia/Shanghai" || resp2.GetResolved().GetCityNameZh() != "北京市" {
		t.Fatalf("unexpected ip2region fallback: %+v", resp2.GetResolved())
	}
}

func TestResolveErrors(t *testing.T) {
	r := New(provider.Set{}, nil)
	if _, err := r.Lookup("not-an-ip"); !errors.Is(err, ErrInvalidIP) {
		t.Fatalf("expected ErrInvalidIP, got %v", err)
	}
	if _, err := r.Lookup("8.8.8.8"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestResolveClassifiesPrivateAndSpecialIPs(t *testing.T) {
	var calls atomic.Int64
	r := New(provider.Set{
		IP2Region: fakeProvider{
			info:  model.SourceInfo{Name: "ip2region", Format: "xdb", Loaded: true},
			rec:   model.GeoRecord{City: "内网IP", ISP: "内网IP"},
			ok:    true,
			calls: &calls,
		},
	}, nil)

	cases := []struct {
		ip        string
		wantIP    string
		wantScope string
	}{
		{"127.0.0.1", "127.0.0.1", ScopeLoopback},
		{"::1", "::1", ScopeLoopback},
		{"10.0.0.1", "10.0.0.1", ScopePrivate},
		{"172.16.5.4", "172.16.5.4", ScopePrivate},
		{"192.168.1.10", "192.168.1.10", ScopePrivate},
		{"::ffff:10.0.0.1", "10.0.0.1", ScopePrivate},
		{"fd00::1", "fd00::1", ScopePrivate},
		{"100.64.0.1", "100.64.0.1", ScopeCGNAT},
		{"169.254.1.1", "169.254.1.1", ScopeLinkLocal},
		{"fe80::1", "fe80::1", ScopeLinkLocal},
		{"224.0.0.251", "224.0.0.251", ScopeLinkLocal},
		{"239.0.0.1", "239.0.0.1", ScopeMulticast},
		{"0.0.0.0", "0.0.0.0", ScopeUnspecified},
	}
	for _, tc := range cases {
		resp, err := r.Lookup(tc.ip)
		if err != nil {
			t.Fatalf("Lookup(%q) error = %v", tc.ip, err)
		}
		got := resp.GetResolved()
		if !got.GetIsPrivate() || got.GetIpScope() != tc.wantScope || got.GetIp() != tc.wantIP || got.GetSource() != "rfc_special" {
			t.Fatalf("Lookup(%q) = %+v, want is_private=true scope=%q ip=%q", tc.ip, got, tc.wantScope, tc.wantIP)
		}
		if got.GetCity() != "" || got.GetCountry() != "" || got.GetIsp() != "" {
			t.Fatalf("Lookup(%q) leaked geo fields: %+v", tc.ip, got)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("non-public IPs must never query providers, got %d calls", calls.Load())
	}
}

func TestReloadSwapsAndClosesOldProviders(t *testing.T) {
	var oldClosed atomic.Bool
	r := New(provider.Set{
		City: fakeProvider{
			info:   model.SourceInfo{Name: "maxmind_city", Loaded: true},
			rec:    model.GeoRecord{Country: "US"},
			ok:     true,
			closed: &oldClosed,
		},
	}, nil)

	r.Reload(provider.Set{
		City: fakeProvider{
			info: model.SourceInfo{Name: "maxmind_city", Loaded: true},
			rec:  model.GeoRecord{Country: "SG"},
			ok:   true,
		},
	}, nil)

	if !oldClosed.Load() {
		t.Fatal("expected old provider to be closed on reload")
	}
	resp, err := r.Lookup("8.8.8.8")
	if err != nil || resp.GetResolved().GetCountry() != "SG" {
		t.Fatalf("unexpected post-reload lookup: resp=%+v err=%v", resp, err)
	}
}
