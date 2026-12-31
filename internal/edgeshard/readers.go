package edgeshard

import (
	"encoding/binary"
	"fmt"
	"net"
	"strings"

	"github.com/lionsoul2014/ip2region/binding/golang/xdb"
	"github.com/oschwald/maxminddb-golang/v2"

	"github.com/solarhell/geoip/internal/model"
	"github.com/solarhell/geoip/internal/provider"
)

type mmdbCityWire struct {
	Country struct {
		ISO   string            `maxminddb:"iso_code"`
		Names map[string]string `maxminddb:"names"`
	} `maxminddb:"country"`
	Subdivisions []struct {
		ISO   string            `maxminddb:"iso_code"`
		Names map[string]string `maxminddb:"names"`
	} `maxminddb:"subdivisions"`
	City struct {
		Names map[string]string `maxminddb:"names"`
	} `maxminddb:"city"`
	Location struct {
		Latitude       float64 `maxminddb:"latitude"`
		Longitude      float64 `maxminddb:"longitude"`
		TimeZone       string  `maxminddb:"time_zone"`
		AccuracyRadius uint16  `maxminddb:"accuracy_radius"`
	} `maxminddb:"location"`
	Traits struct {
		IsAnycast bool `maxminddb:"is_anycast"`
	} `maxminddb:"traits"`
}

type mmdbASNWire struct {
	Number uint   `maxminddb:"autonomous_system_number"`
	Org    string `maxminddb:"autonomous_system_organization"`
}

func pickName(names map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(names[k]); v != "" {
			return v
		}
	}
	return ""
}

func cidrBoundsV4(ipNet *net.IPNet) (uint32, uint32, bool) {
	ip4 := ipNet.IP.To4()
	if ip4 == nil {
		return 0, 0, false
	}
	ones, bits := ipNet.Mask.Size()
	if bits == 128 && ones >= 96 {
		ones -= 96
		bits = 32
	}
	if bits != 32 || ones < 0 || ones > 32 {
		return 0, 0, false
	}
	start := binary.BigEndian.Uint32(ip4)
	var mask uint32
	if ones > 0 {
		mask = ^uint32(0) << uint(32-ones)
	}
	start &= mask
	end := start | ^mask
	return start, end, true
}

func cidrBoundsV6(ipNet *net.IPNet) (u128, u128, bool) {
	ip16 := ipNet.IP.To16()
	if ip16 == nil {
		return u128Zero, u128Zero, false
	}
	ones, bits := ipNet.Mask.Size()
	if bits != 128 || ones < 0 || ones > 128 {
		return u128Zero, u128Zero, false
	}
	start := u128FromBigEndian(ip16)
	var maskHi, maskLo uint64
	switch {
	case ones == 0:
		maskHi, maskLo = 0, 0
	case ones <= 64:
		maskHi = ^uint64(0) << uint(64-ones)
		maskLo = 0
	default:
		maskHi = ^uint64(0)
		maskLo = ^uint64(0) << uint(128-ones)
	}
	start.hi &= maskHi
	start.lo &= maskLo
	end := u128{
		hi: start.hi | ^maskHi,
		lo: start.lo | ^maskLo,
	}
	return start, end, true
}

// ReadMMDBIntervals scans every non-aliased IPv4 and IPv6 network from a MaxMind MMDB file.
func ReadMMDBIntervals(path, sourceName string, kind provider.MMDBKind) ([]IntervalV4, []IntervalV6, model.SourceInfo, error) {
	reader, err := maxminddb.Open(path)
	if err != nil {
		return nil, nil, model.SourceInfo{}, fmt.Errorf("open mmdb %s: %w", path, err)
	}
	defer reader.Close()

	info := model.SourceInfo{
		Name:       sourceName,
		Format:     "mmdb",
		Edition:    reader.Metadata.DatabaseType,
		BuildEpoch: int64(reader.Metadata.BuildEpoch),
		Loaded:     true,
		Note:       fmt.Sprintf("records=%d", reader.Metadata.NodeCount),
	}

	var v4 []IntervalV4
	var v6 []IntervalV6

	nets := reader.Networks(maxminddb.SkipAliasedNetworks)
	for nets.Next() {
		var ipNet *net.IPNet
		var rec model.GeoRecord
		rec.Source = sourceName
		rec.DBEdition = info.Edition
		rec.DBEpoch = info.BuildEpoch

		if kind == provider.KindASN {
			var asn mmdbASNWire
			ipNet, err = nets.Network(&asn)
			if err != nil {
				return nil, nil, model.SourceInfo{}, fmt.Errorf("decode asn network: %w", err)
			}
			if asn.Number == 0 && strings.TrimSpace(asn.Org) == "" {
				continue
			}
			rec.ASN = int64(asn.Number)
			rec.ASNOrg = strings.TrimSpace(asn.Org)
		} else {
			var city mmdbCityWire
			ipNet, err = nets.Network(&city)
			if err != nil {
				return nil, nil, model.SourceInfo{}, fmt.Errorf("decode city network: %w", err)
			}
			rec.Country = strings.ToUpper(strings.TrimSpace(city.Country.ISO))
			rec.CountryName = pickName(city.Country.Names, "en", "zh-CN", "zh")
			if len(city.Subdivisions) > 0 {
				rec.Region = pickName(city.Subdivisions[0].Names, "en", "zh-CN", "zh")
				if iso := strings.TrimSpace(city.Subdivisions[0].ISO); iso != "" && rec.Country != "" {
					rec.SubdivisionCode = rec.Country + "-" + iso
				}
			}
			rec.RegionName = rec.Region
			rec.City = pickName(city.City.Names, "en")
			rec.CityNameZh = pickName(city.City.Names, "zh-CN", "zh")
			rec.Timezone = strings.TrimSpace(city.Location.TimeZone)
			rec.Latitude = city.Location.Latitude
			rec.Longitude = city.Location.Longitude
			rec.AccuracyRadius = int64(city.Location.AccuracyRadius)
			rec.IsAnycast = city.Traits.IsAnycast
			if rec.Country == "" && rec.City == "" && rec.Region == "" && rec.Timezone == "" {
				continue
			}
		}

		if s4, e4, ok := cidrBoundsV4(ipNet); ok {
			v4 = append(v4, IntervalV4{Start: s4, End: e4, Rec: rec})
		} else if s6, e6, ok := cidrBoundsV6(ipNet); ok {
			v6 = append(v6, IntervalV6{Start: s6, End: e6, Rec: rec})
		}
	}
	if err := nets.Err(); err != nil {
		return nil, nil, model.SourceInfo{}, fmt.Errorf("iterate mmdb %s: %w", path, err)
	}
	return v4, v6, info, nil
}

// ReadXDBIntervals scans all sorted IP segments directly from an ip2region v4 or v6 XDB file.
func ReadXDBIntervals(path, sourceName, edition string, expectV6 bool) ([]IntervalV4, []IntervalV6, error) {
	buf, err := xdb.LoadContentFromFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("load xdb %s: %w", path, err)
	}
	hdr, err := xdb.LoadHeaderFromBuff(buf)
	if err != nil {
		return nil, nil, fmt.Errorf("load xdb header %s: %w", path, err)
	}
	ver, err := xdb.VersionFromHeader(hdr)
	if err != nil {
		return nil, nil, fmt.Errorf("xdb version %s: %w", path, err)
	}
	if expectV6 && ver.Id != xdb.IPv6VersionNo {
		return nil, nil, fmt.Errorf("xdb %s: expected IPv6, got %s", path, ver.Name)
	}
	if !expectV6 && ver.Id != xdb.IPv4VersionNo {
		return nil, nil, fmt.Errorf("xdb %s: expected IPv4, got %s", path, ver.Name)
	}
	if hdr.EndIndexPtr < hdr.StartIndexPtr || int(hdr.EndIndexPtr)+ver.SegmentIndexSize > len(buf) {
		return nil, nil, fmt.Errorf("xdb %s: invalid index pointer bounds", path)
	}

	// Cache parsed region strings by (dataPtr, dataLen) to avoid redundant string splitting.
	type dataKey struct {
		ptr uint32
		ln  uint16
	}
	type parsedEntry struct {
		rec model.GeoRecord
		ok  bool
	}
	cache := make(map[dataKey]parsedEntry, 4096)

	resolveData := func(dataLen uint16, dataPtr uint32) (model.GeoRecord, bool) {
		if dataLen == 0 || int(dataPtr)+int(dataLen) > len(buf) {
			return model.GeoRecord{}, false
		}
		k := dataKey{ptr: dataPtr, ln: dataLen}
		if ent, ok := cache[k]; ok {
			return ent.rec, ent.ok
		}
		raw := string(buf[dataPtr : dataPtr+uint32(dataLen)])
		rec, ok := provider.ParseIP2RegionRecord("", raw, sourceName, edition)
		// Skip placeholder/unallocated XDB entries (e.g. "Reserved|0|0|0") that carry no ISO country code.
		if ok && rec.Country == "" {
			ok = false
		}
		cache[k] = parsedEntry{rec: rec, ok: ok}
		return rec, ok
	}

	step := uint32(ver.SegmentIndexSize)
	if !expectV6 {
		est := int((hdr.EndIndexPtr-hdr.StartIndexPtr)/step) + 1
		v4 := make([]IntervalV4, 0, est)
		for pos := hdr.StartIndexPtr; pos <= hdr.EndIndexPtr; pos += step {
			seg := buf[pos : pos+step]
			start := binary.LittleEndian.Uint32(seg[0:4])
			end := binary.LittleEndian.Uint32(seg[4:8])
			dataLen := binary.LittleEndian.Uint16(seg[8:10])
			dataPtr := binary.LittleEndian.Uint32(seg[10:14])
			if start > end {
				continue
			}
			rec, ok := resolveData(dataLen, dataPtr)
			if !ok {
				continue
			}
			v4 = append(v4, IntervalV4{Start: start, End: end, Rec: rec})
		}
		return v4, nil, nil
	}

	est := int((hdr.EndIndexPtr-hdr.StartIndexPtr)/step) + 1
	v6 := make([]IntervalV6, 0, est)
	for pos := hdr.StartIndexPtr; pos <= hdr.EndIndexPtr; pos += step {
		seg := buf[pos : pos+step]
		start := u128FromBigEndian(seg[0:16])
		end := u128FromBigEndian(seg[16:32])
		dataLen := binary.LittleEndian.Uint16(seg[32:34])
		dataPtr := binary.LittleEndian.Uint32(seg[34:38])
		if start.cmp(end) > 0 {
			continue
		}
		rec, ok := resolveData(dataLen, dataPtr)
		if !ok {
			continue
		}
		v6 = append(v6, IntervalV6{Start: start, End: end, Rec: rec})
	}
	return nil, v6, nil
}
