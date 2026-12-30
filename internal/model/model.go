// Package model defines the provider-agnostic GeoIP record and source metadata.
package model

import geoipv1 "github.com/solarhell/geoip/gen/geoip/v1"

type GeoRecord struct {
	IP              string
	Country         string
	CountryName     string
	Region          string
	RegionName      string
	City            string
	CityNameZh      string
	Timezone        string
	Latitude        float64
	Longitude       float64
	AccuracyRadius  int64
	ASN             int64
	ASNOrg          string
	ISP             string
	Source          string
	DBEdition       string
	DBEpoch         int64
	IsAnycast       bool
	SubdivisionCode string
	IsPrivate       bool
	IPScope         string
}

func (r GeoRecord) ToProto() *geoipv1.GeoRecord {
	if r == (GeoRecord{}) {
		return nil
	}
	return &geoipv1.GeoRecord{
		Ip:              r.IP,
		Country:         r.Country,
		CountryName:     r.CountryName,
		Region:          r.Region,
		RegionName:      r.RegionName,
		City:            r.City,
		CityNameZh:      r.CityNameZh,
		Timezone:        r.Timezone,
		Latitude:        r.Latitude,
		Longitude:       r.Longitude,
		AccuracyRadius:  r.AccuracyRadius,
		Asn:             r.ASN,
		AsnOrg:          r.ASNOrg,
		Isp:             r.ISP,
		Source:          r.Source,
		DbEdition:       r.DBEdition,
		DbEpoch:         r.DBEpoch,
		IsAnycast:       r.IsAnycast,
		SubdivisionCode: r.SubdivisionCode,
		IsPrivate:       r.IsPrivate,
		IpScope:         r.IPScope,
	}
}

// SourceInfo describes one loaded authoritative data source exposed on /status and /metrics.
// JSON tags use snake_case (build_epoch) for /status compatibility.
type SourceInfo struct {
	Name       string `json:"name"`
	Format     string `json:"format"`
	Edition    string `json:"edition,omitempty"`
	BuildEpoch int64  `json:"build_epoch"`
	Loaded     bool   `json:"loaded"`
	Note       string `json:"note,omitempty"`
}
