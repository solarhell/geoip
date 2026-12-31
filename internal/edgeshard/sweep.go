package edgeshard

import (
	"encoding/binary"
	"math"
	"sort"
	"strings"

	"github.com/solarhell/geoip/internal/model"
	"github.com/solarhell/geoip/internal/resolver"
)

type u128 struct {
	hi uint64
	lo uint64
}

var (
	u128Zero = u128{0, 0}
	u128Max  = u128{math.MaxUint64, math.MaxUint64}
)

func u128FromBigEndian(b []byte) u128 {
	return u128{
		hi: binary.BigEndian.Uint64(b[0:8]),
		lo: binary.BigEndian.Uint64(b[8:16]),
	}
}

func (a u128) putBigEndian(b []byte) {
	binary.BigEndian.PutUint64(b[0:8], a.hi)
	binary.BigEndian.PutUint64(b[8:16], a.lo)
}

func (a u128) cmp(b u128) int {
	if a.hi < b.hi {
		return -1
	}
	if a.hi > b.hi {
		return 1
	}
	if a.lo < b.lo {
		return -1
	}
	if a.lo > b.lo {
		return 1
	}
	return 0
}

func (a u128) addOne() (u128, bool) {
	if a.lo == math.MaxUint64 {
		if a.hi == math.MaxUint64 {
			return u128Max, false
		}
		return u128{hi: a.hi + 1, lo: 0}, true
	}
	return u128{hi: a.hi, lo: a.lo + 1}, true
}

func (a u128) subOne() u128 {
	if a.lo == 0 {
		return u128{hi: a.hi - 1, lo: math.MaxUint64}
	}
	return u128{hi: a.hi, lo: a.lo - 1}
}

type IntervalV4 struct {
	Start uint32
	End   uint32
	Rec   model.GeoRecord
}

type IntervalV6 struct {
	Start u128
	End   u128
	Rec   model.GeoRecord
}

type recordIdentity struct {
	Country         string
	CountryName     string
	Region          string
	RegionName      string
	City            string
	CityNameZh      string
	SubdivisionCode string
	Timezone        string
	LatE4           int64
	LonE4           int64
	HasCoords       bool
	AccuracyRadius  int64
	ASN             int64
	ASNOrg          string
	ISP             string
	Source          string
	DBEdition       string
	DBEpoch         int64
	IsAnycast       bool
}

func recordKey(r model.GeoRecord) recordIdentity {
	hasCoords := !(r.Latitude == 0 && r.Longitude == 0 && r.AccuracyRadius == 0)
	var latE4, lonE4, acc int64
	if hasCoords {
		latE4 = int64(math.Round(r.Latitude * 1e4))
		lonE4 = int64(math.Round(r.Longitude * 1e4))
		acc = r.AccuracyRadius
	}
	return recordIdentity{
		Country:         r.Country,
		CountryName:     r.CountryName,
		Region:          r.Region,
		RegionName:      r.RegionName,
		City:            r.City,
		CityNameZh:      r.CityNameZh,
		SubdivisionCode: r.SubdivisionCode,
		Timezone:        r.Timezone,
		LatE4:           latE4,
		LonE4:           lonE4,
		HasCoords:       hasCoords,
		AccuracyRadius:  acc,
		ASN:             r.ASN,
		ASNOrg:          r.ASNOrg,
		ISP:             r.ISP,
		Source:          r.Source,
		DBEdition:       r.DBEdition,
		DBEpoch:         r.DBEpoch,
		IsAnycast:       r.IsAnycast,
	}
}

func mergePoint(
	cityRec model.GeoRecord, cityOK bool,
	countryRec model.GeoRecord, countryOK bool,
	asnRec model.GeoRecord, asnOK bool,
	cnRec model.GeoRecord, cnOK bool,
) (model.GeoRecord, bool) {
	// Mirror internal/resolver/resolver.go: ip2region only supplements CN or MaxMind misses.
	prelimCountry := strings.TrimSpace(cityRec.Country)
	if prelimCountry == "" {
		prelimCountry = strings.TrimSpace(countryRec.Country)
	}
	applyCN := cnOK && (prelimCountry == "" || strings.EqualFold(prelimCountry, "CN"))
	if !cityOK && !countryOK && !asnOK && !applyCN {
		return model.GeoRecord{}, false
	}
	return resolver.MergeAuthoritative("", cityRec, cityOK, countryRec, countryOK, asnRec, asnOK, cnRec, applyCN), true
}

// MergeV4Streams performs a 4-way ascending sweep-line merge across City, Country,
// ASN, and ip2region IPv4 interval streams, coalescing adjacent identical records.
func MergeV4Streams(
	city, country, asn, cn []IntervalV4,
	emit func(start, end uint32, rec model.GeoRecord) error,
) error {
	streams := [4][]IntervalV4{city, country, asn, cn}
	for i := range streams {
		sort.Slice(streams[i], func(a, b int) bool {
			if streams[i][a].Start != streams[i][b].Start {
				return streams[i][a].Start < streams[i][b].Start
			}
			return streams[i][a].End < streams[i][b].End
		})
	}

	idx := [4]int{}
	var hasPending bool
	var pendStart, pendEnd uint32
	var pendRec model.GeoRecord
	var pendKey recordIdentity

	flushPending := func() error {
		if !hasPending {
			return nil
		}
		hasPending = false
		return emit(pendStart, pendEnd, pendRec)
	}

	// Start at the smallest start IP across all non-empty streams.
	var cur uint64 = math.MaxUint32 + 1
	for i := 0; i < 4; i++ {
		if len(streams[i]) > 0 && uint64(streams[i][0].Start) < cur {
			cur = uint64(streams[i][0].Start)
		}
	}

	for cur <= math.MaxUint32 {
		cur32 := uint32(cur)
		var recs [4]model.GeoRecord
		var active [4]bool
		nextEdge := uint64(math.MaxUint32) + 1
		anyActive := false

		for i := 0; i < 4; i++ {
			s := streams[i]
			for idx[i] < len(s) && s[idx[i]].End < cur32 {
				idx[i]++
			}
			if idx[i] >= len(s) {
				continue
			}
			iv := s[idx[i]]
			if iv.Start <= cur32 {
				active[i] = true
				recs[i] = iv.Rec
				anyActive = true
				edge := uint64(iv.End) + 1
				if edge < nextEdge {
					nextEdge = edge
				}
			} else {
				if uint64(iv.Start) < nextEdge {
					nextEdge = uint64(iv.Start)
				}
			}
		}

		if !anyActive {
			if nextEdge > math.MaxUint32 {
				break
			}
			if err := flushPending(); err != nil {
				return err
			}
			cur = nextEdge
			continue
		}

		segEnd := uint32(nextEdge - 1)
		if merged, ok := mergePoint(recs[0], active[0], recs[1], active[1], recs[2], active[2], recs[3], active[3]); ok {
			key := recordKey(merged)
			if hasPending && uint64(pendEnd)+1 == cur && pendKey == key {
				pendEnd = segEnd
			} else {
				if err := flushPending(); err != nil {
					return err
				}
				hasPending = true
				pendStart = cur32
				pendEnd = segEnd
				pendRec = merged
				pendKey = key
			}
		} else {
			if err := flushPending(); err != nil {
				return err
			}
		}
		cur = nextEdge
	}

	return flushPending()
}

// MergeV6Streams performs a 4-way ascending sweep-line merge across City, Country,
// ASN, and ip2region IPv6 interval streams, coalescing adjacent identical records.
func MergeV6Streams(
	city, country, asn, cn []IntervalV6,
	emit func(start, end u128, rec model.GeoRecord) error,
) error {
	streams := [4][]IntervalV6{city, country, asn, cn}
	for i := range streams {
		sort.Slice(streams[i], func(a, b int) bool {
			if c := streams[i][a].Start.cmp(streams[i][b].Start); c != 0 {
				return c < 0
			}
			return streams[i][a].End.cmp(streams[i][b].End) < 0
		})
	}

	idx := [4]int{}
	var hasPending bool
	var pendStart, pendEnd u128
	var pendRec model.GeoRecord
	var pendKey recordIdentity

	flushPending := func() error {
		if !hasPending {
			return nil
		}
		hasPending = false
		return emit(pendStart, pendEnd, pendRec)
	}

	hasCur := false
	cur := u128Max
	for i := 0; i < 4; i++ {
		if len(streams[i]) > 0 && (!hasCur || streams[i][0].Start.cmp(cur) < 0) {
			cur = streams[i][0].Start
			hasCur = true
		}
	}
	if !hasCur {
		return nil
	}

	for {
		var recs [4]model.GeoRecord
		var active [4]bool
		anyActive := false
		hasNext := false
		nextEdge := u128Max
		// segEnd tracks the inclusive end of the current elementary interval.
		segEnd := u128Max

		for i := 0; i < 4; i++ {
			s := streams[i]
			for idx[i] < len(s) && s[idx[i]].End.cmp(cur) < 0 {
				idx[i]++
			}
			if idx[i] >= len(s) {
				continue
			}
			iv := s[idx[i]]
			if iv.Start.cmp(cur) <= 0 {
				active[i] = true
				recs[i] = iv.Rec
				anyActive = true
				if iv.End.cmp(segEnd) < 0 {
					segEnd = iv.End
				}
			} else {
				// Upcoming stream starts at iv.Start > cur, so current active segment must stop at iv.Start - 1.
				beforeStart := iv.Start.subOne()
				if beforeStart.cmp(segEnd) < 0 {
					segEnd = beforeStart
				}
				if !hasNext || iv.Start.cmp(nextEdge) < 0 {
					nextEdge = iv.Start
					hasNext = true
				}
			}
		}

		if !anyActive {
			if !hasNext {
				break
			}
			if err := flushPending(); err != nil {
				return err
			}
			cur = nextEdge
			continue
		}

		if merged, ok := mergePoint(recs[0], active[0], recs[1], active[1], recs[2], active[2], recs[3], active[3]); ok {
			key := recordKey(merged)
			if hasPending && pendKey == key {
				if nextAfterPend, okAdd := pendEnd.addOne(); okAdd && nextAfterPend == cur {
					pendEnd = segEnd
				} else {
					if err := flushPending(); err != nil {
						return err
					}
					hasPending = true
					pendStart = cur
					pendEnd = segEnd
					pendRec = merged
					pendKey = key
				}
			} else {
				if err := flushPending(); err != nil {
					return err
				}
				hasPending = true
				pendStart = cur
				pendEnd = segEnd
				pendRec = merged
				pendKey = key
			}
		} else {
			if err := flushPending(); err != nil {
				return err
			}
		}

		nextCur, ok := segEnd.addOne()
		if !ok {
			break
		}
		cur = nextCur
	}

	return flushPending()
}

// Non-public IPv4 blocks clipped out during shard generation (Worker handles these locally in 0ms).
var nonPublicV4Ranges = [][2]uint32{
	{0x00000000, 0x00ffffff}, // 0.0.0.0/8
	{0x0a000000, 0x0affffff}, // 10.0.0.0/8
	{0x64400000, 0x647fffff}, // 100.64.0.0/10
	{0x7f000000, 0x7fffffff}, // 127.0.0.0/8
	{0xa9fe0000, 0xa9feffff}, // 169.254.0.0/16
	{0xac100000, 0xac1fffff}, // 172.16.0.0/12
	{0xc0000000, 0xc00000ff}, // 192.0.0.0/24
	{0xc0000200, 0xc00002ff}, // 192.0.2.0/24
	{0xc0a80000, 0xc0a8ffff}, // 192.168.0.0/16
	{0xc6120000, 0xc613ffff}, // 198.18.0.0/15
	{0xc6336400, 0xc63364ff}, // 198.51.100.0/24
	{0xcb007100, 0xcb0071ff}, // 203.0.113.0/24
	{0xe0000000, 0xffffffff}, // 224.0.0.0/4 + 240.0.0.0/4
}

func clipPublicV4(start, end uint32, emit func(s, e uint32) error) error {
	cur := uint64(start)
	limit := uint64(end)
	for _, blk := range nonPublicV4Ranges {
		bStart, bEnd := uint64(blk[0]), uint64(blk[1])
		if bEnd < cur {
			continue
		}
		if bStart > limit {
			break
		}
		if cur < bStart {
			if err := emit(uint32(cur), uint32(bStart-1)); err != nil {
				return err
			}
		}
		cur = bEnd + 1
		if cur > limit {
			return nil
		}
	}
	if cur <= limit {
		return emit(uint32(cur), uint32(limit))
	}
	return nil
}

// Public IPv6 global unicast (2000::/3) minus documentation/benchmarking/ORCHID.
var nonPublicV6InsideGlobal = [][2]u128{
	// 2001:2::/48 benchmarking
	{{0x2001000200000000, 0}, {0x200100020000ffff, math.MaxUint64}},
	// 2001:10::/28 & 2001:20::/28 ORCHID / ORCHIDv2
	{{0x2001001000000000, 0}, {0x2001002fffffffff, math.MaxUint64}},
	// 2001:db8::/32 documentation
	{{0x20010db800000000, 0}, {0x20010db8ffffffff, math.MaxUint64}},
	// 3fff::/20 documentation (RFC 9637)
	{{0x3fff000000000000, 0}, {0x3fff0fffffffffff, math.MaxUint64}},
}

var (
	v6GlobalStart = u128{0x2000000000000000, 0}
	v6GlobalEnd   = u128{0x3fffffffffffffff, math.MaxUint64}
)

func clipPublicV6(start, end u128, emit func(s, e u128) error) error {
	if end.cmp(v6GlobalStart) < 0 || start.cmp(v6GlobalEnd) > 0 {
		return nil
	}
	cur := start
	if cur.cmp(v6GlobalStart) < 0 {
		cur = v6GlobalStart
	}
	limit := end
	if limit.cmp(v6GlobalEnd) > 0 {
		limit = v6GlobalEnd
	}
	for _, blk := range nonPublicV6InsideGlobal {
		if blk[1].cmp(cur) < 0 {
			continue
		}
		if blk[0].cmp(limit) > 0 {
			break
		}
		if cur.cmp(blk[0]) < 0 {
			if err := emit(cur, blk[0].subOne()); err != nil {
				return err
			}
		}
		nextCur, ok := blk[1].addOne()
		if !ok || nextCur.cmp(limit) > 0 {
			return nil
		}
		cur = nextCur
	}
	if cur.cmp(limit) <= 0 {
		return emit(cur, limit)
	}
	return nil
}
