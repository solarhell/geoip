package provider

import (
	"fmt"
	"net"
	"strings"

	"github.com/lionsoul2014/ip2region/binding/golang/service"

	"github.com/solarhell/geoip/internal/model"
)

type ip2regionProvider struct {
	svc  *service.Ip2Region
	info model.SourceInfo
}

func NewIP2Region(name, v4Path, v6Path string) (Provider, error) {
	var v4Config, v6Config *service.Config
	var err error
	if fileExists(v4Path) {
		v4Config, err = service.NewV4Config(service.VIndexCache, v4Path, 8)
		if err != nil {
			return nil, fmt.Errorf("v4 config: %w", err)
		}
	}
	if fileExists(v6Path) {
		v6Config, err = service.NewV6Config(service.VIndexCache, v6Path, 8)
		if err != nil {
			return nil, fmt.Errorf("v6 config: %w", err)
		}
	}
	if v4Config == nil && v6Config == nil {
		return nil, fmt.Errorf("no ip2region xdb file configured/available")
	}
	svc, err := service.NewIp2Region(v4Config, v6Config)
	if err != nil {
		return nil, err
	}
	info := model.SourceInfo{
		Name:    name,
		Format:  "xdb",
		Edition: "ip2region-v4/v6",
		Loaded:  true,
		Note:    "CN province/city/ISP supplement",
	}
	return &ip2regionProvider{svc: svc, info: info}, nil
}

// ValidateXDB verifies that path is a readable ip2region XDB file matching the expected IP version.
func ValidateXDB(path string, isV6 bool) error {
	var v4Config, v6Config *service.Config
	var err error
	if isV6 {
		v6Config, err = service.NewV6Config(service.NoCache, path, 1)
	} else {
		v4Config, err = service.NewV4Config(service.NoCache, path, 1)
	}
	if err != nil {
		return fmt.Errorf("open xdb: %w", err)
	}
	svc, err := service.NewIp2Region(v4Config, v6Config)
	if err != nil {
		return fmt.Errorf("init xdb: %w", err)
	}
	svc.Close()
	return nil
}

func (p *ip2regionProvider) Info() model.SourceInfo { return p.info }
func (p *ip2regionProvider) Close() error {
	p.svc.Close()
	return nil
}

func cleanField(s string) string {
	s = strings.TrimSpace(s)
	if s == "0" || s == "" {
		return ""
	}
	return s
}

func (p *ip2regionProvider) Lookup(ip net.IP) (model.GeoRecord, bool, error) {
	region, err := p.svc.Search(ip.String())
	if err != nil {
		return model.GeoRecord{}, false, err
	}
	rec, ok := ParseIP2RegionRecord(ip.String(), region, p.info.Name, p.info.Edition)
	return rec, ok, nil
}

// ParseIP2RegionRecord parses a raw ip2region pipe-delimited value
// (country|province|city|isp|iso) into a normalized GeoRecord.
func ParseIP2RegionRecord(ip, region, source, edition string) (model.GeoRecord, bool) {
	region = strings.TrimSpace(region)
	if region == "" {
		return model.GeoRecord{}, false
	}
	parts := strings.Split(region, "|")
	for len(parts) < 5 {
		parts = append(parts, "")
	}
	countryName := cleanField(parts[0])
	province := cleanField(parts[1])
	city := cleanField(parts[2])
	isp := cleanField(parts[3])
	iso := strings.ToUpper(cleanField(parts[4]))
	if iso == "" || (iso == "CN" && province != "") {
		switch {
		case strings.Contains(countryName, "香港") || (countryName == "中国" && strings.Contains(province, "香港")):
			iso = "HK"
		case strings.Contains(countryName, "澳门") || (countryName == "中国" && strings.Contains(province, "澳门")):
			iso = "MO"
		case strings.Contains(countryName, "台湾") || (countryName == "中国" && strings.Contains(province, "台湾")):
			iso = "TW"
		case iso == "" && countryName == "中国":
			iso = "CN"
		}
	}
	if iso == "" && countryName == "" && city == "" {
		return model.GeoRecord{}, false
	}
	tz := ""
	switch iso {
	case "CN":
		tz = "Asia/Shanghai"
	case "HK":
		tz = "Asia/Hong_Kong"
	case "MO":
		tz = "Asia/Macau"
	case "TW":
		tz = "Asia/Taipei"
	}
	rec := model.GeoRecord{
		IP:          ip,
		Country:     iso,
		CountryName: countryName,
		Region:      province,
		RegionName:  province,
		City:        city,
		CityNameZh:  city,
		ISP:         isp,
		Timezone:    tz,
		Source:      source,
		DBEdition:   edition,
	}
	return rec, true
}
