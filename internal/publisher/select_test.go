package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/solarhell/geoip/internal/geoindex"
)

func TestSelectBestCandidatesFreshestWinsAndRejectsCorrupt(t *testing.T) {
	root := t.TempDir()
	outDir := filepath.Join(root, "out")
	cand00 := filepath.Join(root, "00-maxmind")
	cand01 := filepath.Join(root, "01-mirror-a")
	cand02 := filepath.Join(root, "02-mirror-b")
	for _, d := range []string{outDir, cand00, cand01, cand02} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Existing City in outDir has epoch 100.
	writeFile(t, filepath.Join(outDir, "GeoLite2-City.mmdb"), "city-100")
	// Official MaxMind has epoch 200; Mirror A has epoch 300 (freshest valid!);
	// Mirror B claims epoch 400 but fails validation (corrupt).
	writeFile(t, filepath.Join(cand00, "GeoLite2-City.mmdb"), "city-200")
	writeFile(t, filepath.Join(cand01, "GeoLite2-City.mmdb"), "city-300")
	writeFile(t, filepath.Join(cand02, "GeoLite2-City.mmdb"), "city-corrupt")

	// ASN: Official MaxMind (epoch 250) ties Mirror A (epoch 250) -> official wins!
	writeFile(t, filepath.Join(cand00, "GeoLite2-ASN.mmdb"), "asn-official-250")
	writeFile(t, filepath.Join(cand01, "GeoLite2-ASN.mmdb"), "asn-mirror-250")

	// Country: existing outDir (epoch 500) is newer than all candidates (epoch 400) -> keep existing!
	writeFile(t, filepath.Join(outDir, "GeoLite2-Country.mmdb"), "country-existing-500")
	writeFile(t, filepath.Join(cand01, "GeoLite2-Country.mmdb"), "country-stale-400")

	epochs := map[string]int64{
		"city-100":             100,
		"city-200":             200,
		"city-300":             300,
		"city-corrupt":         400,
		"asn-official-250":     250,
		"asn-mirror-250":       250,
		"country-existing-500": 500,
		"country-stale-400":    400,
	}

	selected, err := SelectBestCandidates(SelectBestOptions{
		CandidateDirs: []string{cand00, cand01, cand02},
		OutDir:        outDir,
		Validate: func(_ string, path string) error {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if string(b) == "city-corrupt" {
				return errors.New("corrupt mmdb")
			}
			return nil
		},
		ReadEpoch: func(path string) (int64, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return 0, err
			}
			return epochs[string(b)], nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 3 {
		t.Fatalf("expected 3 selected files, got %+v", selected)
	}

	if got := readFileString(t, filepath.Join(outDir, "GeoLite2-City.mmdb")); got != "city-300" {
		t.Fatalf("City = %q, want freshest valid city-300", got)
	}
	if got := readFileString(t, filepath.Join(outDir, "GeoLite2-ASN.mmdb")); got != "asn-official-250" {
		t.Fatalf("ASN = %q, want tie-break winner asn-official-250", got)
	}
	if got := readFileString(t, filepath.Join(outDir, "GeoLite2-Country.mmdb")); got != "country-existing-500" {
		t.Fatalf("Country = %q, want existing newer country-existing-500", got)
	}
}

func TestPublishMonotonicGuardAndCarryForward(t *testing.T) {
	ctx := context.Background()
	store := newMemStore(time.Now)

	// Seed OSS with newer City (epoch 2000) + existing ip2region_v4.xdb.
	seedIdx := geoindex.Index{
		SchemaVersion: geoindex.SchemaVersion,
		Revision:      "20261230-aaaaaaaa",
		GeneratedAt:   "2026-12-30T00:00:00Z",
		Files: []geoindex.File{
			{
				Name:        "GeoLite2-City.mmdb",
				Source:      "maxmind_city",
				Edition:     "GeoLite2-City",
				BuildEpoch:  2000,
				Size:        10,
				ObjectSize:  12,
				SHA256:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Object:      "objects/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.zst",
				Compression: "zstd",
			},
			{
				Name:        "ip2region_v4.xdb",
				Source:      "ip2region",
				Edition:     "ip2region-v4",
				BuildEpoch:  0,
				Size:        8,
				ObjectSize:  10,
				SHA256:      "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				Object:      "objects/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.zst",
				Compression: "zstd",
			},
		},
	}
	rawIdx, _ := json.Marshal(seedIdx)
	_ = store.PutBytes(ctx, "index.json", rawIdx, "application/json", false)
	_ = store.PutBytes(ctx, seedIdx.Files[0].Object, []byte("zst-city-2000"), "application/octet-stream", false)
	_ = store.PutBytes(ctx, seedIdx.Files[1].Object, []byte("zst-ip2region"), "application/octet-stream", false)

	// Local dir simulates a stateless GitHub Actions runner that got a STALE City
	// (epoch 1500 < remote 2000) and missed ip2region_v4.xdb.
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "GeoLite2-City.mmdb"), "stale-city-1500")
	writeFile(t, filepath.Join(dir, "ip2region_v6.xdb"), "new-v6-xdb")

	pub, err := New(Options{
		DataDir:      dir,
		Targets:      []Target{{Name: "primary", Store: store}},
		RequireCity:  true,
		GCGraceDays:  7,
		Validate:     func(string, string) error { return nil },
		ReadMMDBMeta: func(string) (string, int64, error) { return "GeoLite2-City", 1500, nil },
		Now:          func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := pub.Publish(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.KeptRemoteFiles != 2 {
		t.Fatalf("expected 2 kept remote files (newer City + missing ip2region_v4), got %d", res.KeptRemoteFiles)
	}
	if len(res.Index.Files) != 3 {
		t.Fatalf("expected 3 total files in merged index, got %+v", res.Index.Files)
	}
	for _, f := range res.Index.Files {
		if f.Name == "GeoLite2-City.mmdb" && f.BuildEpoch != 2000 {
			t.Fatalf("City was downgraded to %d, want remote 2000", f.BuildEpoch)
		}
	}

	// With AllowDowngrade=true, local epoch 1500 explicitly replaces remote 2000.
	pubDown, err := New(Options{
		DataDir:        dir,
		Targets:        []Target{{Name: "primary", Store: store}},
		RequireCity:    true,
		GCGraceDays:    7,
		AllowDowngrade: true,
		Validate:       func(string, string) error { return nil },
		ReadMMDBMeta:   func(string) (string, int64, error) { return "GeoLite2-City", 1500, nil },
		Now:            func() time.Time { return time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	resDown, err := pubDown.Publish(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range resDown.Index.Files {
		if f.Name == "GeoLite2-City.mmdb" && f.BuildEpoch != 1500 {
			t.Fatalf("AllowDowngrade City epoch = %d, want 1500", f.BuildEpoch)
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
