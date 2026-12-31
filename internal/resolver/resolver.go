package resolver

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"

	geoipv1 "github.com/solarhell/geoip/gen/geoip/v1"
	"github.com/solarhell/geoip/internal/model"
	"github.com/solarhell/geoip/internal/provider"
)

var (
	ErrInvalidIP = errors.New("invalid ip address")
	ErrNotFound  = errors.New("no geo record found")
	cgnatPrefix  = netip.MustParsePrefix("100.64.0.0/10")
)

const (
	ScopePublic      = "public"
	ScopePrivate     = "private"
	ScopeLoopback    = "loopback"
	ScopeCGNAT       = "cgnat"
	ScopeLinkLocal   = "link_local"
	ScopeMulticast   = "multicast"
	ScopeUnspecified = "unspecified"
)

func classifyIPScope(addr netip.Addr) (bool, string) {
	switch {
	case addr.IsUnspecified():
		return true, ScopeUnspecified
	case addr.IsLoopback():
		return true, ScopeLoopback
	case addr.IsPrivate():
		return true, ScopePrivate
	case cgnatPrefix.Contains(addr):
		return true, ScopeCGNAT
	case addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast():
		return true, ScopeLinkLocal
	case addr.IsMulticast():
		return true, ScopeMulticast
	default:
		return false, ScopePublic
	}
}

type Resolver struct {
	mu    sync.RWMutex
	set   provider.Set
	notes []string
}

func New(set provider.Set, notes []string) *Resolver {
	return &Resolver{set: set, notes: append([]string(nil), notes...)}
}

func (r *Resolver) Close() {
	r.mu.Lock()
	old := r.set
	r.set = provider.Set{}
	r.mu.Unlock()
	old.Close()
}

// Reload atomically swaps in a freshly loaded provider set. Old providers are
// closed only after all in-flight lookups release the read lock.
func (r *Resolver) Reload(set provider.Set, notes []string) {
	r.mu.Lock()
	old := r.set
	r.set = set
	r.notes = append([]string(nil), notes...)
	old.Close()
	r.mu.Unlock()
}

func (r *Resolver) Sources() []model.SourceInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.set.Infos()
}

func (r *Resolver) LoadedCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.set.LoadedCount()
}

func (r *Resolver) Notes() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.notes...)
}

func (r *Resolver) Lookup(ipStr string) (*geoipv1.LookupResponse, error) {
	ipStr = strings.TrimSpace(ipStr)
	addr, err := netip.ParseAddr(ipStr)
	if err != nil {
		return nil, fmt.Errorf("%w: %q", ErrInvalidIP, ipStr)
	}
	addr = addr.Unmap()

	if isPrivate, scope := classifyIPScope(addr); isPrivate {
		rec := model.GeoRecord{
			IP:        addr.String(),
			Source:    "rfc_special",
			IsPrivate: true,
			IPScope:   scope,
		}
		return &geoipv1.LookupResponse{Resolved: rec.ToProto()}, nil
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	ip := net.IP(addr.AsSlice())
	canonicalIP := addr.String()

	var (
		cityRec, countryRec, asnRec, cnRec model.GeoRecord
		cityOK, countryOK, asnOK, cnOK     bool
	)

	if r.set.City != nil {
		if rec, ok, err := r.set.City.Lookup(ip); err == nil && ok {
			cityRec, cityOK = rec, true
		}
	}
	if r.set.Country != nil && (!cityOK || cityRec.Country == "") {
		if rec, ok, err := r.set.Country.Lookup(ip); err == nil && ok {
			countryRec, countryOK = rec, true
		}
	}
	if r.set.ASN != nil {
		if rec, ok, err := r.set.ASN.Lookup(ip); err == nil && ok {
			asnRec, asnOK = rec, true
		}
	}

	prelimCountry := firstNonEmpty(cityRec.Country, countryRec.Country)
	if r.set.IP2Region != nil && (prelimCountry == "" || strings.EqualFold(prelimCountry, "CN")) {
		if rec, ok, err := r.set.IP2Region.Lookup(ip); err == nil && ok {
			cnRec, cnOK = rec, true
		}
	}

	if !cityOK && !countryOK && !asnOK && !cnOK {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, canonicalIP)
	}

	out := MergeAuthoritative(canonicalIP, cityRec, cityOK, countryRec, countryOK, asnRec, asnOK, cnRec, cnOK)
	return &geoipv1.LookupResponse{Resolved: out.ToProto()}, nil
}

// MergeAuthoritative combines provider lookups using the authoritative chain:
// MaxMind City -> MaxMind Country fallback -> MaxMind ASN -> ip2region CN supplement.
func MergeAuthoritative(
	ip string,
	cityRec model.GeoRecord, cityOK bool,
	countryRec model.GeoRecord, countryOK bool,
	asnRec model.GeoRecord, asnOK bool,
	cnRec model.GeoRecord, cnOK bool,
) model.GeoRecord {
	r := model.GeoRecord{
		IP:        ip,
		IsPrivate: false,
		IPScope:   ScopePublic,
	}

	if cityOK {
		r.Country = strings.ToUpper(strings.TrimSpace(cityRec.Country))
		r.CountryName = strings.TrimSpace(cityRec.CountryName)
		r.SubdivisionCode = strings.TrimSpace(cityRec.SubdivisionCode)
		r.Region = strings.TrimSpace(cityRec.Region)
		r.RegionName = firstNonEmpty(cityRec.RegionName, cityRec.Region)
		r.City = strings.TrimSpace(cityRec.City)
		r.CityNameZh = strings.TrimSpace(cityRec.CityNameZh)
		r.Timezone = strings.TrimSpace(cityRec.Timezone)
		r.Latitude = cityRec.Latitude
		r.Longitude = cityRec.Longitude
		r.AccuracyRadius = cityRec.AccuracyRadius
		r.IsAnycast = cityRec.IsAnycast
		r.Source = cityRec.Source
		r.DBEdition = cityRec.DBEdition
		r.DBEpoch = cityRec.DBEpoch
	}

	if countryOK {
		if r.Country == "" {
			r.Country = strings.ToUpper(strings.TrimSpace(countryRec.Country))
		}
		if r.CountryName == "" {
			r.CountryName = strings.TrimSpace(countryRec.CountryName)
		}
		if r.Source == "" {
			r.Source = countryRec.Source
			r.DBEdition = countryRec.DBEdition
			r.DBEpoch = countryRec.DBEpoch
		}
	}

	if asnOK {
		r.ASN = asnRec.ASN
		r.ASNOrg = strings.TrimSpace(asnRec.ASNOrg)
		if r.Source == "" {
			r.Source = asnRec.Source
			r.DBEdition = asnRec.DBEdition
			r.DBEpoch = asnRec.DBEpoch
		}
	}

	if cnOK {
		if r.Country == "" {
			r.Country = strings.ToUpper(strings.TrimSpace(cnRec.Country))
		}
		if r.CountryName == "" {
			r.CountryName = strings.TrimSpace(cnRec.CountryName)
		}
		if r.Timezone == "" && strings.EqualFold(r.Country, "CN") {
			r.Timezone = strings.TrimSpace(cnRec.Timezone)
		} else if r.Timezone == "" && !cityOK && !countryOK {
			r.Timezone = strings.TrimSpace(cnRec.Timezone)
		}
		if strings.EqualFold(r.Country, "CN") {
			if v := strings.TrimSpace(cnRec.Region); v != "" {
				r.Region = v
				r.RegionName = firstNonEmpty(cnRec.RegionName, v)
			}
			if v := strings.TrimSpace(cnRec.City); v != "" {
				r.City = v
			}
			if v := strings.TrimSpace(cnRec.CityNameZh); v != "" {
				r.CityNameZh = v
			} else if r.CityNameZh == "" && r.City != "" {
				r.CityNameZh = r.City
			}
			if v := strings.TrimSpace(cnRec.ISP); v != "" {
				r.ISP = v
			}
		}
		if r.Source == "" {
			r.Source = cnRec.Source
			r.DBEdition = cnRec.DBEdition
			r.DBEpoch = cnRec.DBEpoch
		}
	}

	if r.ISP == "" && r.ASNOrg != "" {
		r.ISP = r.ASNOrg
	}

	return r
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
