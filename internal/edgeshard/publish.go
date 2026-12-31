package edgeshard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/solarhell/geoip/internal/model"
	"github.com/solarhell/geoip/internal/ossclient"
	"github.com/solarhell/geoip/internal/provider"
)

type Target struct {
	Name  string
	Store ossclient.Store
}

type PublishOptions struct {
	DataDir        string
	Prefix         string
	Targets        []Target
	IPv4PrefixBits int
	IPv6PrefixBits int
	GCGraceDays    int
	Force          bool
	Concurrency    int
	Now            func() time.Time
	Logger         *slog.Logger
}

type PublishResult struct {
	Manifest       Manifest
	TotalShards    int
	UploadedShards int
	SkippedShards  int
	DeletedObjects int
	V4Ranges       int
	V6Ranges       int
}

type shardBlob struct {
	key  string
	data []byte
}

type compiledData struct {
	manifest Manifest
	blobs    map[string][]byte // object key -> gzipped shard bytes
	v4Ranges int
	v6Ranges int
}

// CompileStreams builds all IPv4 and IPv6 GEOS v1 edge shards from already-loaded interval streams.
func CompileStreams(
	v4City, v4Country, v4ASN, v4CN []IntervalV4,
	v6City, v6Country, v6ASN, v6CN []IntervalV6,
	sources []model.SourceInfo,
	dbEdition string,
	dbEpoch int64,
	prefix string,
	v4Bits, v6Bits int,
	now time.Time,
) (compiledData, error) {
	prefix = NormalizeEdgePrefix(prefix)
	if v4Bits <= 0 {
		v4Bits = DefaultIPv4PrefixBits
	}
	if v6Bits <= 0 {
		v6Bits = DefaultIPv6PrefixBits
	}

	out := compiledData{
		manifest: Manifest{
			SchemaVersion:  FormatVersion,
			GeneratedAt:    now.UTC().Format(time.RFC3339),
			IPv4PrefixBits: v4Bits,
			IPv6PrefixBits: v6Bits,
			DBEdition:      dbEdition,
			DBEpoch:        dbEpoch,
			Sources:        sources,
			V4Shards:       make(map[string]string),
			V6Shards:       make(map[string]string),
		},
		blobs: make(map[string][]byte),
	}

	// Stream IPv4 into bucketed shards (sorted sweep guarantees each bucket finishes cleanly).
	v4Shift := uint(32 - v4Bits)
	v4BucketMask := uint32((1 << v4Shift) - 1)
	var curV4Bucket uint32
	hasV4Bucket := false
	var v4Ranges []V4Range
	var v4Dict []model.GeoRecord
	v4DictIdx := make(map[recordIdentity]uint32)

	flushV4 := func() error {
		if !hasV4Bucket || len(v4Ranges) == 0 {
			hasV4Bucket = false
			v4Ranges = v4Ranges[:0]
			v4Dict = v4Dict[:0]
			clear(v4DictIdx)
			return nil
		}
		gz, sha, err := EncodeShardV4(v4Ranges, v4Dict)
		if err != nil {
			return err
		}
		bucketKey := fmt.Sprintf("%0*x", hexWidth(v4Bits), curV4Bucket)
		objKey := ShardKey(prefix, sha)
		out.manifest.V4Shards[bucketKey] = objKey
		out.blobs[objKey] = gz
		out.v4Ranges += len(v4Ranges)

		hasV4Bucket = false
		v4Ranges = v4Ranges[:0]
		v4Dict = v4Dict[:0]
		clear(v4DictIdx)
		return nil
	}

	err := MergeV4Streams(v4City, v4Country, v4ASN, v4CN, func(start, end uint32, rec model.GeoRecord) error {
		return clipPublicV4(start, end, func(ps, pe uint32) error {
			rk := recordKey(rec)
			cur := uint64(ps)
			limit := uint64(pe)
			for cur <= limit {
				c32 := uint32(cur)
				b := c32 >> v4Shift
				bEnd := uint64((b << v4Shift) | v4BucketMask)
				segEnd := limit
				if bEnd < segEnd {
					segEnd = bEnd
				}
				if hasV4Bucket && b != curV4Bucket {
					if err := flushV4(); err != nil {
						return err
					}
				}
				if !hasV4Bucket {
					curV4Bucket = b
					hasV4Bucket = true
				}
				idx, ok := v4DictIdx[rk]
				if !ok {
					idx = uint32(len(v4Dict))
					v4Dict = append(v4Dict, rec)
					v4DictIdx[rk] = idx
				}
				v4Ranges = append(v4Ranges, V4Range{Start: c32, End: uint32(segEnd), RecIdx: idx})
				cur = segEnd + 1
			}
			return nil
		})
	})
	if err != nil {
		return compiledData{}, err
	}
	if err := flushV4(); err != nil {
		return compiledData{}, err
	}

	// Stream IPv6 into bucketed shards (sorted sweep over 2000::/3).
	v6Shift := uint(64 - v6Bits)
	v6BucketHiMask := (uint64(1) << v6Shift) - 1
	var curV6Bucket uint64
	hasV6Bucket := false
	var v6Ranges []V6Range
	var v6Dict []model.GeoRecord
	v6DictIdx := make(map[recordIdentity]uint32)

	flushV6 := func() error {
		if !hasV6Bucket || len(v6Ranges) == 0 {
			hasV6Bucket = false
			v6Ranges = v6Ranges[:0]
			v6Dict = v6Dict[:0]
			clear(v6DictIdx)
			return nil
		}
		gz, sha, err := EncodeShardV6(v6Ranges, v6Dict)
		if err != nil {
			return err
		}
		bucketKey := fmt.Sprintf("%0*x", hexWidth(v6Bits), curV6Bucket)
		objKey := ShardKey(prefix, sha)
		out.manifest.V6Shards[bucketKey] = objKey
		out.blobs[objKey] = gz
		out.v6Ranges += len(v6Ranges)

		hasV6Bucket = false
		v6Ranges = v6Ranges[:0]
		v6Dict = v6Dict[:0]
		clear(v6DictIdx)
		return nil
	}

	err = MergeV6Streams(v6City, v6Country, v6ASN, v6CN, func(start, end u128, rec model.GeoRecord) error {
		return clipPublicV6(start, end, func(ps, pe u128) error {
			rk := recordKey(rec)
			cur := ps
			for cur.cmp(pe) <= 0 {
				b := cur.hi >> v6Shift
				bEnd := u128{hi: (b << v6Shift) | v6BucketHiMask, lo: ^uint64(0)}
				segEnd := pe
				if bEnd.cmp(segEnd) < 0 {
					segEnd = bEnd
				}
				if hasV6Bucket && b != curV6Bucket {
					if err := flushV6(); err != nil {
						return err
					}
				}
				if !hasV6Bucket {
					curV6Bucket = b
					hasV6Bucket = true
				}
				idx, ok := v6DictIdx[rk]
				if !ok {
					idx = uint32(len(v6Dict))
					v6Dict = append(v6Dict, rec)
					v6DictIdx[rk] = idx
				}
				v6Ranges = append(v6Ranges, V6Range{Start: cur, End: segEnd, RecIdx: idx})
				nextCur, ok := segEnd.addOne()
				if !ok {
					break
				}
				cur = nextCur
			}
			return nil
		})
	})
	if err != nil {
		return compiledData{}, err
	}
	if err := flushV6(); err != nil {
		return compiledData{}, err
	}

	out.manifest.Revision = computeManifestRevision(now, out.manifest.V4Shards, out.manifest.V6Shards)
	return out, nil
}

func computeManifestRevision(now time.Time, v4, v6 map[string]string) string {
	h := sha256.New()
	writeMap := func(tag string, m map[string]string) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		_, _ = h.Write([]byte(tag))
		for _, k := range keys {
			_, _ = h.Write([]byte(k))
			_, _ = h.Write([]byte("="))
			_, _ = h.Write([]byte(m[k]))
			_, _ = h.Write([]byte("\n"))
		}
	}
	writeMap("v4\n", v4)
	writeMap("v6\n", v6)
	digest := hex.EncodeToString(h.Sum(nil))
	return fmt.Sprintf("%s-%s", now.UTC().Format("20060102"), digest[:8])
}

// CompileFromDir reads available MaxMind MMDB and ip2region XDB databases from
// dataDir and compiles them into GEOS v1 edge shards.
func CompileFromDir(dataDir, prefix string, v4Bits, v6Bits int, now time.Time) (compiledData, error) {
	var (
		v4City, v4Country, v4ASN, v4CN []IntervalV4
		v6City, v6Country, v6ASN, v6CN []IntervalV6
		sources                        []model.SourceInfo
		dbEdition                      string
		dbEpoch                        int64
	)

	fileExists := func(p string) bool {
		st, err := os.Stat(p)
		return err == nil && st.Mode().IsRegular()
	}

	if p := filepath.Join(dataDir, "GeoLite2-City.mmdb"); fileExists(p) {
		c4, c6, info, err := ReadMMDBIntervals(p, "maxmind_city", provider.KindCity)
		if err != nil {
			return compiledData{}, err
		}
		v4City, v6City = c4, c6
		sources = append(sources, info)
		dbEdition = info.Edition
		dbEpoch = info.BuildEpoch
	}
	if p := filepath.Join(dataDir, "GeoLite2-Country.mmdb"); fileExists(p) {
		c4, c6, info, err := ReadMMDBIntervals(p, "maxmind_country", provider.KindCountry)
		if err != nil {
			return compiledData{}, err
		}
		v4Country, v6Country = c4, c6
		sources = append(sources, info)
		if dbEdition == "" {
			dbEdition = info.Edition
			dbEpoch = info.BuildEpoch
		}
	}
	if p := filepath.Join(dataDir, "GeoLite2-ASN.mmdb"); fileExists(p) {
		a4, a6, info, err := ReadMMDBIntervals(p, "maxmind_asn", provider.KindASN)
		if err != nil {
			return compiledData{}, err
		}
		v4ASN, v6ASN = a4, a6
		sources = append(sources, info)
	}

	hasIP2 := false
	if p := filepath.Join(dataDir, "ip2region_v4.xdb"); fileExists(p) {
		x4, _, err := ReadXDBIntervals(p, "ip2region", "ip2region-v4/v6", false)
		if err != nil {
			return compiledData{}, err
		}
		v4CN = x4
		hasIP2 = true
	}
	if p := filepath.Join(dataDir, "ip2region_v6.xdb"); fileExists(p) {
		_, x6, err := ReadXDBIntervals(p, "ip2region", "ip2region-v4/v6", true)
		if err != nil {
			return compiledData{}, err
		}
		v6CN = x6
		hasIP2 = true
	}
	if hasIP2 {
		sources = append(sources, model.SourceInfo{
			Name:    "ip2region",
			Format:  "xdb",
			Edition: "ip2region-v4/v6",
			Loaded:  true,
			Note:    "CN province/city/ISP supplement",
		})
	}

	if len(sources) == 0 {
		return compiledData{}, fmt.Errorf("edgeshard: no GeoIP databases found in %s", dataDir)
	}

	return CompileStreams(
		v4City, v4Country, v4ASN, v4CN,
		v6City, v6Country, v6ASN, v6CN,
		sources, dbEdition, dbEpoch, prefix, v4Bits, v6Bits, now,
	)
}

// Publish compiles GEOS v1 edge shards from opts.DataDir and incrementally
// uploads only new content-addressed shards + atomic manifest.json to targets.
func Publish(ctx context.Context, opts PublishOptions) (PublishResult, error) {
	if strings.TrimSpace(opts.DataDir) == "" {
		return PublishResult{}, fmt.Errorf("edgeshard: data_dir is required")
	}
	if len(opts.Targets) == 0 {
		return PublishResult{}, fmt.Errorf("edgeshard: at least one target is required")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	prefix := NormalizeEdgePrefix(opts.Prefix)
	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = 16
	}

	now := nowFn().UTC()
	compiled, err := CompileFromDir(opts.DataDir, prefix, opts.IPv4PrefixBits, opts.IPv6PrefixBits, now)
	if err != nil {
		return PublishResult{}, err
	}

	return publishCompiled(ctx, compiled, prefix, opts.Targets, opts.GCGraceDays, opts.Force, concurrency, now, log)
}

func publishCompiled(
	ctx context.Context,
	compiled compiledData,
	prefix string,
	targets []Target,
	gcGraceDays int,
	force bool,
	concurrency int,
	now time.Time,
	log *slog.Logger,
) (PublishResult, error) {
	if log == nil {
		log = slog.Default()
	}
	res := PublishResult{
		Manifest:    compiled.manifest,
		TotalShards: len(compiled.blobs),
		V4Ranges:    compiled.v4Ranges,
		V6Ranges:    compiled.v6Ranges,
	}

	manifestBody, err := json.Marshal(compiled.manifest)
	if err != nil {
		return PublishResult{}, err
	}
	manifestKey := ManifestKey(prefix)
	historyKey := HistoryKey(prefix, compiled.manifest.Revision)

	for _, target := range targets {
		existingShards := make(map[string]bool)
		var prevManifest Manifest
		if raw, err := target.Store.GetBytes(ctx, manifestKey); err == nil {
			if json.Unmarshal(raw, &prevManifest) == nil {
				for _, k := range prevManifest.V4Shards {
					existingShards[k] = true
				}
				for _, k := range prevManifest.V6Shards {
					existingShards[k] = true
				}
				if !force && prevManifest.Revision == compiled.manifest.Revision &&
					prevManifest.DBEpoch == compiled.manifest.DBEpoch {
					log.Info("edge shards already up to date; skipping target",
						"target", target.Name, "revision", prevManifest.Revision)
					res.SkippedShards += len(compiled.blobs)
					continue
				}
			}
		}

		// Upload only content-addressed shards not present in the previous manifest.
		var toUpload []shardBlob
		for key, data := range compiled.blobs {
			if !force && existingShards[key] {
				res.SkippedShards++
				continue
			}
			toUpload = append(toUpload, shardBlob{key: key, data: data})
		}

		uploaded, skipped, err := uploadShardsConcurrently(ctx, target.Store, toUpload, concurrency)
		if err != nil {
			return PublishResult{}, fmt.Errorf("upload edge shards to %s: %w", target.Name, err)
		}
		res.UploadedShards += uploaded
		res.SkippedShards += skipped

		if err := target.Store.PutBytes(ctx, historyKey, manifestBody, "application/json", false); err != nil {
			return PublishResult{}, fmt.Errorf("upload edge history to %s: %w", target.Name, err)
		}
		if err := target.Store.PutBytes(ctx, manifestKey, manifestBody, "application/json", false); err != nil {
			return PublishResult{}, fmt.Errorf("upload edge manifest to %s: %w", target.Name, err)
		}

		if gcGraceDays >= 0 {
			cutoff := now.Add(-time.Duration(gcGraceDays) * 24 * time.Hour)
			res.DeletedObjects += pruneOldEdgeObjects(ctx, target, prefix, compiled.manifest, cutoff, log)
		}
	}

	log.Info("edge shards published",
		"revision", compiled.manifest.Revision,
		"total_shards", res.TotalShards,
		"uploaded_shards", res.UploadedShards,
		"skipped_shards", res.SkippedShards,
		"v4_ranges", res.V4Ranges,
		"v6_ranges", res.V6Ranges,
		"deleted_objects", res.DeletedObjects,
	)
	return res, nil
}

func uploadShardsConcurrently(
	ctx context.Context,
	store ossclient.Store,
	blobs []shardBlob,
	concurrency int,
) (int, int, error) {
	if len(blobs) == 0 {
		return 0, 0, nil
	}
	if concurrency > len(blobs) {
		concurrency = len(blobs)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan shardBlob)
	var uploaded, skipped atomic.Int64
	var firstErr error
	var errOnce sync.Once
	var wg sync.WaitGroup

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range jobs {
				if ctx.Err() != nil {
					return
				}
				err := store.PutBytes(ctx, b.key, b.data, "application/octet-stream", true)
				if err != nil {
					if ossclient.IsAlreadyExists(err) {
						skipped.Add(1)
						continue
					}
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
				uploaded.Add(1)
			}
		}()
	}

	for _, b := range blobs {
		select {
		case <-ctx.Done():
			break
		case jobs <- b:
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()

	if firstErr != nil {
		return int(uploaded.Load()), int(skipped.Load()), firstErr
	}
	return int(uploaded.Load()), int(skipped.Load()), nil
}

func pruneOldEdgeObjects(
	ctx context.Context,
	target Target,
	prefix string,
	current Manifest,
	cutoff time.Time,
	log *slog.Logger,
) int {
	keep := make(map[string]bool, len(current.V4Shards)+len(current.V6Shards)+1)
	for _, k := range current.V4Shards {
		keep[k] = true
	}
	for _, k := range current.V6Shards {
		keep[k] = true
	}
	keep[HistoryKey(prefix, current.Revision)] = true

	deleted := 0
	for _, pfx := range []string{ShardsPrefix(prefix), HistoryPrefix(prefix)} {
		objs, err := target.Store.ListObjects(ctx, pfx)
		if err != nil {
			log.Warn("edge gc list failed", "target", target.Name, "prefix", pfx, "error", err)
			continue
		}
		for _, obj := range objs {
			if keep[obj.Key] {
				continue
			}
			if !obj.LastModified.IsZero() && !obj.LastModified.Before(cutoff) {
				continue
			}
			if err := target.Store.DeleteObject(ctx, obj.Key); err != nil {
				log.Warn("edge gc delete failed", "target", target.Name, "key", obj.Key, "error", err)
				continue
			}
			deleted++
		}
	}
	return deleted
}
