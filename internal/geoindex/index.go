// Package geoindex defines the OSS GeoIP index and artifact layout shared
// by geoip-publisher and geosync.
package geoindex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	SchemaVersion = 1
	DefaultPrefix = ""
)

// File describes one immutable content-addressed DB artifact.
type File struct {
	Name        string `json:"name"` // logical file name, e.g. GeoLite2-City.mmdb
	Source      string `json:"source"`
	Edition     string `json:"edition"`
	BuildEpoch  int64  `json:"build_epoch"`
	Size        int64  `json:"size"`        // uncompressed bytes
	ObjectSize  int64  `json:"object_size"` // compressed bytes
	SHA256      string `json:"sha256"`
	Object      string `json:"object"`      // key relative to bucket root
	Compression string `json:"compression"` // zstd
}

// Index is published at <prefix>/index.json (or index.json at bucket root) and
// is the single control-plane pointer for all authoritative DB files.
type Index struct {
	SchemaVersion int    `json:"schema_version"`
	Revision      string `json:"revision"` // human-readable version, e.g. 20261230-58c6c234
	GeneratedAt   string `json:"generated_at"`
	Files         []File `json:"files"`
}

// Spec describes one authoritative GeoIP artifact.
type Spec struct {
	Name    string
	Source  string
	Kind    string // mmdb | xdb
	Edition string // fallback edition for xdb
}

// AllSpecs returns the 5 authoritative GeoIP artifacts.
func AllSpecs() []Spec {
	return []Spec{
		{Name: "GeoLite2-City.mmdb", Source: "maxmind_city", Kind: "mmdb"},
		{Name: "GeoLite2-Country.mmdb", Source: "maxmind_country", Kind: "mmdb"},
		{Name: "GeoLite2-ASN.mmdb", Source: "maxmind_asn", Kind: "mmdb"},
		{Name: "ip2region_v4.xdb", Source: "ip2region", Kind: "xdb", Edition: "ip2region-v4"},
		{Name: "ip2region_v6.xdb", Source: "ip2region", Kind: "xdb", Edition: "ip2region-v6"},
	}
}

// SpecByName looks up an authoritative artifact spec by logical file name.
func SpecByName(name string) (Spec, bool) {
	for _, s := range AllSpecs() {
		if s.Name == name {
			return s, true
		}
	}
	return Spec{}, false
}

// Paths maps each authoritative artifact name to its local path under dataDir.
func Paths(dataDir string) map[string]string {
	out := make(map[string]string, len(AllSpecs()))
	for _, s := range AllSpecs() {
		out[s.Name] = filepath.Join(dataDir, s.Name)
	}
	return out
}

func NormalizePrefix(p string) string {
	return strings.Trim(strings.TrimSpace(p), "/")
}

func joinPrefix(prefix, suffix string) string {
	p := NormalizePrefix(prefix)
	if p == "" {
		return suffix
	}
	return p + "/" + suffix
}

func IndexKey(prefix string) string {
	return joinPrefix(prefix, "index.json")
}

func ObjectsPrefix(prefix string) string {
	return joinPrefix(prefix, "objects/")
}

func ObjectKey(prefix, sum string) string {
	return ObjectsPrefix(prefix) + sum + ".zst"
}

func HistoryPrefix(prefix string) string {
	return joinPrefix(prefix, "history/")
}

func HistoryKey(prefix, revision string) string {
	return HistoryPrefix(prefix) + revision + ".json"
}

// ValidateRevision rejects empty or path-unsafe revision strings.
func ValidateRevision(rev string) error {
	rev = strings.TrimSpace(rev)
	if rev == "" || strings.Contains(rev, "/") || strings.Contains(rev, "\\") || strings.Contains(rev, "..") {
		return fmt.Errorf("invalid revision %q", rev)
	}
	for _, r := range rev {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return fmt.Errorf("invalid character in revision %q", rev)
		}
	}
	return nil
}

// Validate checks index integrity and rejects unsafe object keys/names.
func (idx *Index) Validate(prefix string) error {
	if idx.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported index schema_version %d", idx.SchemaVersion)
	}
	if err := ValidateRevision(idx.Revision); err != nil {
		return fmt.Errorf("index %w", err)
	}
	if len(idx.Files) == 0 {
		return fmt.Errorf("index has no files")
	}
	seen := make(map[string]bool, len(idx.Files))
	objPrefix := ObjectsPrefix(prefix)
	for _, f := range idx.Files {
		if f.Name == "" || strings.Contains(f.Name, "/") || strings.Contains(f.Name, "..") {
			return fmt.Errorf("invalid file name %q", f.Name)
		}
		if seen[f.Name] {
			return fmt.Errorf("duplicate file %q", f.Name)
		}
		seen[f.Name] = true
		if len(f.SHA256) != 64 {
			return fmt.Errorf("invalid sha256 for %s", f.Name)
		}
		if _, err := hex.DecodeString(f.SHA256); err != nil {
			return fmt.Errorf("invalid sha256 for %s: %w", f.Name, err)
		}
		if f.Object != objPrefix+f.SHA256+".zst" {
			return fmt.Errorf("unexpected object key %q for %s", f.Object, f.Name)
		}
		if f.Size <= 0 || f.ObjectSize < 0 {
			return fmt.Errorf("invalid size for %s", f.Name)
		}
		if f.Compression != "zstd" {
			return fmt.Errorf("unsupported compression %q for %s", f.Compression, f.Name)
		}
	}
	return nil
}

// ContentHash returns a deterministic 8-hex-char fingerprint over the sorted file set.
func ContentHash(files []File) string {
	cp := append([]File(nil), files...)
	sort.Slice(cp, func(i, j int) bool { return cp[i].Name < cp[j].Name })
	b, _ := json.Marshal(cp)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:4])
}

// FormatRevision builds a human-readable, chronologically sortable revision
// such as "20261230-58c6c234" from UTC date and file content hash.
func FormatRevision(at time.Time, files []File) string {
	return at.UTC().Format("20060102") + "-" + ContentHash(files)
}

// CleanObject validates that key is strictly under the index object prefix.
func CleanObject(prefix, key string) (string, error) {
	p := ObjectsPrefix(prefix)
	cleaned := path.Clean(key)
	if cleaned != key || strings.HasPrefix(key, "/") || !strings.HasPrefix(key, p) || strings.Contains(key, "..") {
		return "", fmt.Errorf("invalid object key %q", key)
	}
	return key, nil
}
