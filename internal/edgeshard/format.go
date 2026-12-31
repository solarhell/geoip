// Package edgeshard compiles authoritative GeoIP databases (MaxMind GeoLite2 +
// ip2region) into compact, content-addressed binary shards (GEOS v1) for
// zero-server Cloudflare Worker + R2 edge lookups.
package edgeshard

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/solarhell/geoip/internal/model"
)

const (
	Magic                 = "GEOS"
	FormatVersion         = 1
	HeaderSize            = 16
	DefaultIPv4PrefixBits = 8  // ~220 public non-empty buckets (~180 KB avg gzipped)
	DefaultIPv6PrefixBits = 16 // ~300-500 public non-empty buckets in 2000::/3
	DefaultEdgePrefix     = "edge/v1"
)

type Manifest struct {
	SchemaVersion  int                `json:"schema_version"`
	Revision       string             `json:"revision"`
	GeneratedAt    string             `json:"generated_at"`
	IPv4PrefixBits int                `json:"ipv4_prefix_bits"`
	IPv6PrefixBits int                `json:"ipv6_prefix_bits"`
	DBEdition      string             `json:"db_edition"`
	DBEpoch        int64              `json:"db_epoch"`
	Sources        []model.SourceInfo `json:"sources,omitempty"`
	V4Shards       map[string]string  `json:"v4_shards"`
	V6Shards       map[string]string  `json:"v6_shards"`
}

type V4Range struct {
	Start  uint32
	End    uint32
	RecIdx uint32
}

type V6Range struct {
	Start  u128
	End    u128
	RecIdx uint32
}

func NormalizeEdgePrefix(prefix string) string {
	p := strings.Trim(strings.TrimSpace(prefix), "/")
	if p == "" {
		return DefaultEdgePrefix
	}
	return p
}

func ManifestKey(prefix string) string {
	return NormalizeEdgePrefix(prefix) + "/manifest.json"
}

func HistoryKey(prefix, revision string) string {
	return NormalizeEdgePrefix(prefix) + "/history/" + revision + ".json"
}

func HistoryPrefix(prefix string) string {
	return NormalizeEdgePrefix(prefix) + "/history/"
}

func ShardKey(prefix, sha string) string {
	return NormalizeEdgePrefix(prefix) + "/shards/" + sha + ".bin.gz"
}

func ShardsPrefix(prefix string) string {
	return NormalizeEdgePrefix(prefix) + "/shards/"
}

func hexWidth(bits int) int {
	return (bits + 3) / 4
}

func V4BucketKey(ip uint32, prefixBits int) string {
	bucket := ip >> uint(32-prefixBits)
	return fmt.Sprintf("%0*x", hexWidth(prefixBits), bucket)
}

func V6BucketKey(hi uint64, prefixBits int) string {
	bucket := hi >> uint(64-prefixBits)
	return fmt.Sprintf("%0*x", hexWidth(prefixBits), bucket)
}

// Tuple representation (18 fixed positions) minimizes repeated JSON keys in shard dictionaries:
// [country, country_name, region, region_name, city, city_name_zh, subdivision_code, timezone,
//  lat, lon, accuracy_radius, asn, asn_org, isp, source, db_edition, db_epoch, is_anycast]
func encodeDictJSON(dict []model.GeoRecord) ([]byte, error) {
	rows := make([][18]any, len(dict))
	for i, r := range dict {
		var lat, lon, acc any
		hasCoords := !(r.Latitude == 0 && r.Longitude == 0 && r.AccuracyRadius == 0)
		if hasCoords {
			lat = math.Round(r.Latitude*1e4) / 1e4
			lon = math.Round(r.Longitude*1e4) / 1e4
			if r.AccuracyRadius > 0 {
				acc = r.AccuracyRadius
			}
		}
		var asn any
		if r.ASN > 0 {
			asn = r.ASN
		}
		var epoch any
		if r.DBEpoch > 0 {
			epoch = r.DBEpoch
		}
		anycast := 0
		if r.IsAnycast {
			anycast = 1
		}
		rows[i] = [18]any{
			r.Country,
			r.CountryName,
			r.Region,
			r.RegionName,
			r.City,
			r.CityNameZh,
			r.SubdivisionCode,
			r.Timezone,
			lat,
			lon,
			acc,
			asn,
			r.ASNOrg,
			r.ISP,
			r.Source,
			r.DBEdition,
			epoch,
			anycast,
		}
	}
	return json.Marshal(rows)
}

func decodeDictJSON(raw []byte) ([]model.GeoRecord, error) {
	var rows [][]json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	out := make([]model.GeoRecord, len(rows))
	for i, row := range rows {
		if len(row) < 18 {
			return nil, fmt.Errorf("edgeshard: dict row %d has %d fields, want 18", i, len(row))
		}
		var r model.GeoRecord
		_ = json.Unmarshal(row[0], &r.Country)
		_ = json.Unmarshal(row[1], &r.CountryName)
		_ = json.Unmarshal(row[2], &r.Region)
		_ = json.Unmarshal(row[3], &r.RegionName)
		_ = json.Unmarshal(row[4], &r.City)
		_ = json.Unmarshal(row[5], &r.CityNameZh)
		_ = json.Unmarshal(row[6], &r.SubdivisionCode)
		_ = json.Unmarshal(row[7], &r.Timezone)
		var lat, lon *float64
		_ = json.Unmarshal(row[8], &lat)
		_ = json.Unmarshal(row[9], &lon)
		if lat != nil && lon != nil {
			r.Latitude = *lat
			r.Longitude = *lon
		}
		var acc, asn, epoch *int64
		_ = json.Unmarshal(row[10], &acc)
		if acc != nil {
			r.AccuracyRadius = *acc
		}
		_ = json.Unmarshal(row[11], &asn)
		if asn != nil {
			r.ASN = *asn
		}
		_ = json.Unmarshal(row[12], &r.ASNOrg)
		_ = json.Unmarshal(row[13], &r.ISP)
		_ = json.Unmarshal(row[14], &r.Source)
		_ = json.Unmarshal(row[15], &r.DBEdition)
		_ = json.Unmarshal(row[16], &epoch)
		if epoch != nil {
			r.DBEpoch = *epoch
		}
		var anycast int
		_ = json.Unmarshal(row[17], &anycast)
		r.IsAnycast = anycast != 0
		r.IPScope = "public"
		out[i] = r
	}
	return out, nil
}

// EncodeShardV4 serializes sorted IPv4 ranges and their deduplicated record
// dictionary into a gzip-compressed GEOS v1 binary shard, returning the gzip
// payload and its SHA-256 hex digest.
func EncodeShardV4(ranges []V4Range, dict []model.GeoRecord) ([]byte, string, error) {
	dictBytes, err := encodeDictJSON(dict)
	if err != nil {
		return nil, "", err
	}
	raw := make([]byte, HeaderSize+len(ranges)*12+len(dictBytes))
	copy(raw[0:4], Magic)
	raw[4] = FormatVersion
	raw[5] = 4
	binary.BigEndian.PutUint32(raw[8:12], uint32(len(ranges)))
	binary.BigEndian.PutUint32(raw[12:16], uint32(len(dictBytes)))

	off := HeaderSize
	for _, rg := range ranges {
		binary.BigEndian.PutUint32(raw[off:off+4], rg.Start)
		binary.BigEndian.PutUint32(raw[off+4:off+8], rg.End)
		binary.BigEndian.PutUint32(raw[off+8:off+12], rg.RecIdx)
		off += 12
	}
	copy(raw[off:], dictBytes)
	return gzipAndHash(raw)
}

// EncodeShardV6 serializes sorted IPv6 ranges and their deduplicated record
// dictionary into a gzip-compressed GEOS v1 binary shard.
func EncodeShardV6(ranges []V6Range, dict []model.GeoRecord) ([]byte, string, error) {
	dictBytes, err := encodeDictJSON(dict)
	if err != nil {
		return nil, "", err
	}
	raw := make([]byte, HeaderSize+len(ranges)*36+len(dictBytes))
	copy(raw[0:4], Magic)
	raw[4] = FormatVersion
	raw[5] = 16
	binary.BigEndian.PutUint32(raw[8:12], uint32(len(ranges)))
	binary.BigEndian.PutUint32(raw[12:16], uint32(len(dictBytes)))

	off := HeaderSize
	for _, rg := range ranges {
		rg.Start.putBigEndian(raw[off : off+16])
		rg.End.putBigEndian(raw[off+16 : off+32])
		binary.BigEndian.PutUint32(raw[off+32:off+36], rg.RecIdx)
		off += 36
	}
	copy(raw[off:], dictBytes)
	return gzipAndHash(raw)
}

func gzipAndHash(raw []byte) ([]byte, string, error) {
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, "", err
	}
	// Deterministic gzip header (zero modtime) so identical content always yields identical SHA-256.
	gw.Header.OS = 255
	if _, err := gw.Write(raw); err != nil {
		_ = gw.Close()
		return nil, "", err
	}
	if err := gw.Close(); err != nil {
		return nil, "", err
	}
	gz := buf.Bytes()
	sum := sha256.Sum256(gz)
	return gz, hex.EncodeToString(sum[:]), nil
}

// DecodeShard decodes a gzip-compressed GEOS v1 shard (for validation & tests).
func DecodeShard(gz []byte) (int, []V4Range, []V6Range, []model.GeoRecord, error) {
	gr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return 0, nil, nil, nil, err
	}
	defer gr.Close()
	raw, err := io.ReadAll(gr)
	if err != nil {
		return 0, nil, nil, nil, err
	}
	if len(raw) < HeaderSize || string(raw[0:4]) != Magic {
		return 0, nil, nil, nil, fmt.Errorf("edgeshard: invalid magic")
	}
	if raw[4] != FormatVersion {
		return 0, nil, nil, nil, fmt.Errorf("edgeshard: unsupported version %d", raw[4])
	}
	addrBytes := int(raw[5])
	if addrBytes != 4 && addrBytes != 16 {
		return 0, nil, nil, nil, fmt.Errorf("edgeshard: invalid addr_bytes %d", addrBytes)
	}
	rangeCount := int(binary.BigEndian.Uint32(raw[8:12]))
	dictLen := int(binary.BigEndian.Uint32(raw[12:16]))
	entrySize := addrBytes*2 + 4
	tableEnd := HeaderSize + rangeCount*entrySize
	if tableEnd+dictLen != len(raw) {
		return 0, nil, nil, nil, fmt.Errorf("edgeshard: truncated or trailing bytes")
	}
	dict, err := decodeDictJSON(raw[tableEnd:])
	if err != nil {
		return 0, nil, nil, nil, err
	}

	if addrBytes == 4 {
		ranges := make([]V4Range, rangeCount)
		off := HeaderSize
		for i := range ranges {
			ranges[i] = V4Range{
				Start:  binary.BigEndian.Uint32(raw[off : off+4]),
				End:    binary.BigEndian.Uint32(raw[off+4 : off+8]),
				RecIdx: binary.BigEndian.Uint32(raw[off+8 : off+12]),
			}
			off += 12
		}
		return 4, ranges, nil, dict, nil
	}

	ranges := make([]V6Range, rangeCount)
	off := HeaderSize
	for i := range ranges {
		ranges[i] = V6Range{
			Start:  u128FromBigEndian(raw[off : off+16]),
			End:    u128FromBigEndian(raw[off+16 : off+32]),
			RecIdx: binary.BigEndian.Uint32(raw[off+32 : off+36]),
		}
		off += 36
	}
	return 16, nil, ranges, dict, nil
}
