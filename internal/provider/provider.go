package provider

import (
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/solarhell/geoip/internal/model"
)

type Provider interface {
	Info() model.SourceInfo
	Lookup(ip net.IP) (model.GeoRecord, bool, error)
	Close() error
}

// Set holds the 4 authoritative GeoIP providers.
type Set struct {
	City      Provider
	Country   Provider
	ASN       Provider
	IP2Region Provider
}

func (s Set) All() []Provider {
	out := make([]Provider, 0, 4)
	for _, p := range []Provider{s.City, s.Country, s.ASN, s.IP2Region} {
		if p != nil {
			out = append(out, p)
		}
	}
	return out
}

func (s Set) Infos() []model.SourceInfo {
	ps := s.All()
	out := make([]model.SourceInfo, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.Info())
	}
	return out
}

func (s Set) LoadedCount() int {
	n := 0
	for _, p := range s.All() {
		if p.Info().Loaded {
			n++
		}
	}
	return n
}

func (s Set) Close() {
	for _, p := range s.All() {
		_ = p.Close()
	}
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

// LoadDir opens all available authoritative GeoIP databases inside dataDir.
// Missing optional files are recorded in notes; corrupt existing files return an error.
func LoadDir(dataDir string) (Set, []string, error) {
	var set Set
	var notes []string
	fail := func(err error) (Set, []string, error) {
		set.Close()
		return Set{}, nil, err
	}

	cityPath := filepath.Join(dataDir, "GeoLite2-City.mmdb")
	if fileExists(cityPath) {
		p, err := NewMMDB("maxmind_city", cityPath, KindCity)
		if err != nil {
			return fail(fmt.Errorf("maxmind_city: %w", err))
		}
		set.City = p
	} else {
		notes = append(notes, "maxmind_city file missing")
	}

	countryPath := filepath.Join(dataDir, "GeoLite2-Country.mmdb")
	if fileExists(countryPath) {
		p, err := NewMMDB("maxmind_country", countryPath, KindCountry)
		if err != nil {
			return fail(fmt.Errorf("maxmind_country: %w", err))
		}
		set.Country = p
	} else {
		notes = append(notes, "maxmind_country file missing")
	}

	asnPath := filepath.Join(dataDir, "GeoLite2-ASN.mmdb")
	if fileExists(asnPath) {
		p, err := NewMMDB("maxmind_asn", asnPath, KindASN)
		if err != nil {
			return fail(fmt.Errorf("maxmind_asn: %w", err))
		}
		set.ASN = p
	} else {
		notes = append(notes, "maxmind_asn file missing")
	}

	v4Path := filepath.Join(dataDir, "ip2region_v4.xdb")
	v6Path := filepath.Join(dataDir, "ip2region_v6.xdb")
	if fileExists(v4Path) || fileExists(v6Path) {
		p, err := NewIP2Region("ip2region", v4Path, v6Path)
		if err != nil {
			return fail(fmt.Errorf("ip2region: %w", err))
		}
		set.IP2Region = p
	} else {
		notes = append(notes, "ip2region xdb files missing")
	}

	return set, notes, nil
}

// ValidateFile verifies that a candidate GeoIP database file can be opened and
// parsed before it is published to OSS or atomically swapped into place.
func ValidateFile(logicalName, path string) error {
	switch logicalName {
	case "GeoLite2-City.mmdb", "GeoLite2-Country.mmdb", "GeoLite2-ASN.mmdb":
		return ValidateMMDB(path)
	case "ip2region_v4.xdb":
		return ValidateXDB(path, false)
	case "ip2region_v6.xdb":
		return ValidateXDB(path, true)
	default:
		return fmt.Errorf("unknown geoip artifact %q", logicalName)
	}
}
