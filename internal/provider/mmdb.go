package provider

import (
	"fmt"
	"net"
	"strings"

	"github.com/oschwald/maxminddb-golang/v2"

	"github.com/solarhell/geoip/internal/model"
)

type MMDBKind int

const (
	KindCity MMDBKind = iota
	KindCountry
	KindASN
)

type mmdbProvider struct {
	name   string
	kind   MMDBKind
	reader *maxminddb.Reader
	info   model.SourceInfo
}

type mmdbCityRecord struct {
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

type mmdbASNRecord struct {
	Number uint   `maxminddb:"autonomous_system_number"`
	Org    string `maxminddb:"autonomous_system_organization"`
}

func NewMMDB(name, path string, kind MMDBKind) (Provider, error) {
	reader, err := maxminddb.Open(path)
	if err != nil {
		return nil, err
	}
	info := model.SourceInfo{
		Name:       name,
		Format:     "mmdb",
		Edition:    reader.Metadata.DatabaseType,
		BuildEpoch: int64(reader.Metadata.BuildEpoch),
		Loaded:     true,
		Note:       fmt.Sprintf("records=%d", reader.Metadata.NodeCount),
	}
	return &mmdbProvider{name: name, kind: kind, reader: reader, info: info}, nil
}

// ValidateMMDB verifies that path is a readable MMDB file with valid metadata.
func ValidateMMDB(path string) error {
	r, err := maxminddb.Open(path)
	if err != nil {
		return fmt.Errorf("open mmdb: %w", err)
	}
	return r.Close()
}

func (p *mmdbProvider) Info() model.SourceInfo { return p.info }
func (p *mmdbProvider) Close() error           { return p.reader.Close() }

func pickName(names map[string]string, keys ...string) string {
	if len(names) == 0 {
		return ""
	}
	for _, k := range keys {
		if v := strings.TrimSpace(names[k]); v != "" {
			return v
		}
	}
	return ""
}

func (p *mmdbProvider) Lookup(ip net.IP) (model.GeoRecord, bool, error) {
	rec := model.GeoRecord{
		IP:        ip.String(),
		Source:    p.name,
		DBEdition: p.info.Edition,
		DBEpoch:   p.info.BuildEpoch,
	}
	if p.kind == KindASN {
		var asn mmdbASNRecord
		if err := p.reader.Lookup(ip, &asn); err != nil {
			return rec, false, err
		}
		if asn.Number == 0 && asn.Org == "" {
			return rec, false, nil
		}
		rec.ASN = int64(asn.Number)
		rec.ASNOrg = strings.TrimSpace(asn.Org)
		return rec, true, nil
	}
	var city mmdbCityRecord
	if err := p.reader.Lookup(ip, &city); err != nil {
		return rec, false, err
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
		return rec, false, nil
	}
	return rec, true, nil
}
