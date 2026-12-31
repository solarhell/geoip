package edgeshard

import (
	"context"
	"encoding/binary"
	"io"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/solarhell/geoip/internal/model"
	"github.com/solarhell/geoip/internal/ossclient"
)

func mustV4(s string) uint32 {
	a := netip.MustParseAddr(s).As4()
	return binary.BigEndian.Uint32(a[:])
}

func mustV6(s string) u128 {
	a := netip.MustParseAddr(s).As16()
	return u128FromBigEndian(a[:])
}

type fakeStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	modTime map[string]time.Time
	puts    int
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		objects: make(map[string][]byte),
		modTime: make(map[string]time.Time),
	}
}

func (f *fakeStore) PutBytes(_ context.Context, key string, body []byte, _ string, forbidOverwrite bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if forbidOverwrite {
		if _, ok := f.objects[key]; ok {
			return ossclient.ErrAlreadyExistsForTest()
		}
	}
	cp := append([]byte(nil), body...)
	f.objects[key] = cp
	f.modTime[key] = time.Now()
	f.puts++
	return nil
}

func (f *fakeStore) PutFile(ctx context.Context, key, filePath, contentType string, forbidOverwrite bool) error {
	b, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	return f.PutBytes(ctx, key, b, contentType, forbidOverwrite)
}

func (f *fakeStore) GetBytes(_ context.Context, key string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objects[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), b...), nil
}

func (f *fakeStore) Open(context.Context, string) (io.ReadCloser, error) { return nil, os.ErrNotExist }

func (f *fakeStore) ListObjects(_ context.Context, prefix string) ([]ossclient.ObjectInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ossclient.ObjectInfo
	for k, v := range f.objects {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			out = append(out, ossclient.ObjectInfo{Key: k, Size: int64(len(v)), LastModified: f.modTime[k]})
		}
	}
	return out, nil
}

func (f *fakeStore) DeleteObject(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, key)
	delete(f.modTime, key)
	return nil
}

func TestCompileAndRoundTripV4AndV6ShardsWithMergeParity(t *testing.T) {
	now := time.Date(2026, 12, 31, 6, 0, 0, 0, time.UTC)

	v4City := []IntervalV4{
		// Public US Google DNS range spanning across a /10 boundary? Keep in 8.8.8.0/24
		{
			Start: mustV4("8.8.8.0"),
			End:   mustV4("8.8.8.255"),
			Rec: model.GeoRecord{
				Country: "US", CountryName: "United States",
				Region: "California", RegionName: "California",
				City: "Mountain View", SubdivisionCode: "US-CA",
				Timezone: "America/Los_Angeles",
				Latitude: 37.386, Longitude: -122.0838, AccuracyRadius: 1000,
				IsAnycast: true, Source: "maxmind_city", DBEdition: "GeoLite2-City", DBEpoch: 1767150000,
			},
		},
		// CN range supplemented by ip2region
		{
			Start: mustV4("114.114.114.0"),
			End:   mustV4("114.114.114.255"),
			Rec: model.GeoRecord{
				Country: "CN", CountryName: "China",
				Region: "Jiangsu", City: "Nanjing", Timezone: "Asia/Shanghai",
				Source: "maxmind_city", DBEdition: "GeoLite2-City", DBEpoch: 1767150000,
			},
		},
		// Private range that MUST be stripped out during edge shard compilation
		{
			Start: mustV4("10.0.0.0"),
			End:   mustV4("10.255.255.255"),
			Rec:   model.GeoRecord{Country: "US", Source: "maxmind_city"},
		},
	}
	v4ASN := []IntervalV4{
		{Start: mustV4("8.8.8.0"), End: mustV4("8.8.8.255"), Rec: model.GeoRecord{ASN: 15169, ASNOrg: "Google LLC"}},
		{Start: mustV4("114.114.114.0"), End: mustV4("114.114.114.255"), Rec: model.GeoRecord{ASN: 4134, ASNOrg: "Chinanet"}},
	}
	v4CN := []IntervalV4{
		// Should NOT override US range
		{Start: mustV4("8.8.8.0"), End: mustV4("8.8.8.255"), Rec: model.GeoRecord{Country: "US", City: "ShouldNotOverride"}},
		// Should enrich CN range with Chinese province/city/ISP
		{Start: mustV4("114.114.114.0"), End: mustV4("114.114.114.255"), Rec: model.GeoRecord{Country: "CN", Region: "江苏省", RegionName: "江苏省", City: "南京市", CityNameZh: "南京市", ISP: "电信"}},
	}

	v6City := []IntervalV6{
		{
			Start: mustV6("2001:4860:4860::"),
			End:   mustV6("2001:4860:4860:ffff:ffff:ffff:ffff:ffff"),
			Rec: model.GeoRecord{
				Country: "US", CountryName: "United States",
				City: "Mountain View", Timezone: "America/Los_Angeles",
				Latitude: 37.386, Longitude: -122.0838, AccuracyRadius: 1000,
				Source: "maxmind_city", DBEdition: "GeoLite2-City", DBEpoch: 1767150000,
			},
		},
		// Documentation range 2001:db8::/32 MUST be clipped out
		{
			Start: mustV6("2001:db8::"),
			End:   mustV6("2001:db8:ffff:ffff:ffff:ffff:ffff:ffff"),
			Rec:   model.GeoRecord{Country: "US", Source: "maxmind_city"},
		},
	}
	v6ASN := []IntervalV6{
		{
			Start: mustV6("2001:4860:4860::"),
			End:   mustV6("2001:4860:4860:ffff:ffff:ffff:ffff:ffff"),
			Rec:   model.GeoRecord{ASN: 15169, ASNOrg: "Google LLC"},
		},
	}

	compiled, err := CompileStreams(
		v4City, nil, v4ASN, v4CN,
		v6City, nil, v6ASN, nil,
		nil, "GeoLite2-City", 1767150000, DefaultEdgePrefix,
		DefaultIPv4PrefixBits, DefaultIPv6PrefixBits, now,
	)
	if err != nil {
		t.Fatalf("CompileStreams failed: %v", err)
	}

	// Verify private 10.0.0.0/8 was excluded and 2001:db8::/32 was clipped out of the 2001::/16 shard.
	if _, exists := compiled.manifest.V4Shards[V4BucketKey(mustV4("10.0.0.1"), DefaultIPv4PrefixBits)]; exists {
		t.Fatal("10.0.0.0/8 private block should not be emitted into edge shards")
	}
	if docKey := compiled.manifest.V6Shards[V6BucketKey(mustV6("2001:db8::1").hi, DefaultIPv6PrefixBits)]; docKey != "" {
		_, _, docRanges, _, err := DecodeShard(compiled.blobs[docKey])
		if err != nil {
			t.Fatalf("decode 2001 shard: %v", err)
		}
		target := mustV6("2001:db8::1")
		for _, rg := range docRanges {
			if rg.Start.cmp(target) <= 0 && target.cmp(rg.End) <= 0 {
				t.Fatalf("2001:db8::/32 documentation block should not appear in shard ranges: %+v", rg)
			}
		}
	}

	// Decode 8.8.8.8 shard and check authoritative merge fields.
	usKey := compiled.manifest.V4Shards[V4BucketKey(mustV4("8.8.8.8"), DefaultIPv4PrefixBits)]
	if usKey == "" {
		t.Fatal("missing shard for 8.8.8.8")
	}
	addrBytes, v4r, _, dict, err := DecodeShard(compiled.blobs[usKey])
	if err != nil || addrBytes != 4 || len(v4r) != 1 || len(dict) != 1 {
		t.Fatalf("unexpected US shard decode: addrBytes=%d v4=%+v dict=%+v err=%v", addrBytes, v4r, dict, err)
	}
	gotUS := dict[v4r[0].RecIdx]
	if gotUS.Country != "US" || gotUS.City != "Mountain View" || gotUS.ASN != 15169 || gotUS.ISP != "Google LLC" || !gotUS.IsAnycast {
		t.Fatalf("unexpected merged US record: %+v", gotUS)
	}

	// Decode 114.114.114.114 shard and check ip2region CN enrichment.
	cnKey := compiled.manifest.V4Shards[V4BucketKey(mustV4("114.114.114.114"), DefaultIPv4PrefixBits)]
	_, cnRanges, _, cnDict, err := DecodeShard(compiled.blobs[cnKey])
	if err != nil || len(cnRanges) != 1 {
		t.Fatalf("unexpected CN shard decode: err=%v ranges=%+v", err, cnRanges)
	}
	gotCN := cnDict[cnRanges[0].RecIdx]
	if gotCN.Country != "CN" || gotCN.RegionName != "江苏省" || gotCN.City != "南京市" || gotCN.ISP != "电信" || gotCN.ASN != 4134 {
		t.Fatalf("unexpected merged CN record: %+v", gotCN)
	}

	// Decode IPv6 2001:4860:4860::8888 shard.
	v6Key := compiled.manifest.V6Shards[V6BucketKey(mustV6("2001:4860:4860::8888").hi, DefaultIPv6PrefixBits)]
	addrBytes6, _, v6r, dict6, err := DecodeShard(compiled.blobs[v6Key])
	if err != nil || addrBytes6 != 16 || len(v6r) != 1 || len(dict6) != 1 {
		t.Fatalf("unexpected IPv6 shard decode: addrBytes=%d v6=%+v err=%v", addrBytes6, v6r, err)
	}
	if dict6[0].ASN != 15169 || dict6[0].Country != "US" {
		t.Fatalf("unexpected IPv6 merged record: %+v", dict6[0])
	}

	// Test incremental publish: second publish with identical shards uploads 0 new shard blobs.
	store := newFakeStore()
	res1, err := publishCompiled(context.Background(), compiled, DefaultEdgePrefix, []Target{{Name: "r2", Store: store}}, 7, false, 4, now, nil)
	if err != nil {
		t.Fatalf("first publish failed: %v", err)
	}
	if res1.UploadedShards != 3 || res1.SkippedShards != 0 {
		t.Fatalf("unexpected first publish counts: %+v", res1)
	}

	res2, err := publishCompiled(context.Background(), compiled, DefaultEdgePrefix, []Target{{Name: "r2", Store: store}}, 7, false, 4, now, nil)
	if err != nil {
		t.Fatalf("second publish failed: %v", err)
	}
	if res2.UploadedShards != 0 || res2.SkippedShards != 3 {
		t.Fatalf("expected second publish to skip all unchanged shards, got: %+v", res2)
	}
}
