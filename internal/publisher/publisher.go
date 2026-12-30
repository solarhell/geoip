// Package publisher validates authoritative GeoIP databases, uploads
// content-addressed zstd artifacts to OSS mirrors, records rollback history,
// and prunes unreferenced objects older than the grace window.
package publisher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/oschwald/maxminddb-golang"

	"github.com/solarhell/geoip/internal/geoindex"
	"github.com/solarhell/geoip/internal/ossclient"
	"github.com/solarhell/geoip/internal/provider"
)

type Target struct {
	Name  string
	Store ossclient.Store
}

type Options struct {
	DataDir        string
	Prefix         string
	Targets        []Target
	RequireCity    bool
	GCGraceDays    int
	Force          bool
	AllowDowngrade bool
	Validate       func(logicalName, path string) error         // defaults to provider.ValidateFile
	ReadMMDBMeta   func(path string) (string, int64, error)     // defaults to readMMDBMeta
	Now            func() time.Time                             // defaults to time.Now
	Logger         *slog.Logger
}

type Result struct {
	Index           geoindex.Index
	UploadedObjects int
	SkippedObjects  int
	SkippedTargets  int
	DeletedObjects  int
	KeptRemoteFiles int
}

type Publisher struct {
	opts         Options
	prefix       string
	validate     func(logicalName, path string) error
	readMMDBMeta func(path string) (string, int64, error)
	now          func() time.Time
	log          *slog.Logger
}

func New(opts Options) (*Publisher, error) {
	if strings.TrimSpace(opts.DataDir) == "" {
		return nil, fmt.Errorf("publisher: data dir is required")
	}
	if len(opts.Targets) == 0 {
		return nil, fmt.Errorf("publisher: at least one OSS target is required")
	}
	validate := opts.Validate
	if validate == nil {
		validate = provider.ValidateFile
	}
	metaFn := opts.ReadMMDBMeta
	if metaFn == nil {
		metaFn = readMMDBMeta
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Publisher{
		opts:         opts,
		prefix:       geoindex.NormalizePrefix(opts.Prefix),
		validate:     validate,
		readMMDBMeta: metaFn,
		now:          nowFn,
		log:          log,
	}, nil
}

func (p *Publisher) Publish(ctx context.Context) (Result, error) {
	var files []geoindex.File
	srcPaths := make(map[string]string)
	haveCity := false

	for _, spec := range geoindex.AllSpecs() {
		srcPath := filepath.Join(p.opts.DataDir, spec.Name)
		st, err := os.Stat(srcPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return Result{}, fmt.Errorf("stat %s: %w", srcPath, err)
		}
		if !st.Mode().IsRegular() {
			return Result{}, fmt.Errorf("%s is not a regular file", srcPath)
		}
		if err := p.validate(spec.Name, srcPath); err != nil {
			return Result{}, fmt.Errorf("validate %s: %w", spec.Name, err)
		}
		edition := spec.Edition
		epoch := int64(0)
		if spec.Kind == "mmdb" {
			metaEdition, metaEpoch, err := p.readMMDBMeta(srcPath)
			if err != nil {
				return Result{}, fmt.Errorf("read mmdb metadata %s: %w", spec.Name, err)
			}
			if metaEdition != "" {
				edition = metaEdition
			}
			if metaEpoch > 0 {
				epoch = metaEpoch
			}
		}
		if spec.Name == "GeoLite2-City.mmdb" {
			haveCity = true
		}
		sum, size, err := sha256File(srcPath)
		if err != nil {
			return Result{}, err
		}
		srcPaths[sum] = srcPath
		files = append(files, geoindex.File{
			Name:        spec.Name,
			Source:      spec.Source,
			Edition:     edition,
			BuildEpoch:  epoch,
			Size:        size,
			SHA256:      sum,
			Object:      geoindex.ObjectKey(p.prefix, sum),
			Compression: "zstd",
		})
	}

	if len(files) == 0 {
		return Result{}, fmt.Errorf("publisher: no authoritative GeoIP files found in %s", p.opts.DataDir)
	}
	if p.opts.RequireCity && !haveCity {
		return Result{}, fmt.Errorf("publisher: required GeoLite2-City.mmdb is missing in %s", p.opts.DataDir)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })

	tmpDir, err := os.MkdirTemp("", "geoip-publish-*")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(tmpDir)

	compressedPaths := make(map[string]string, len(files))
	for i := range files {
		outPath := filepath.Join(tmpDir, files[i].SHA256+".zst")
		objSize, err := compressZstd(srcPaths[files[i].SHA256], outPath)
		if err != nil {
			return Result{}, fmt.Errorf("compress %s: %w", files[i].Name, err)
		}
		files[i].ObjectSize = objSize
		compressedPaths[files[i].SHA256] = outPath
	}

	now := p.now().UTC()

	// Read current remote indexes once to guard against stale-mirror downgrades
	// and missing optional artifacts on stateless runners (e.g. GitHub Actions).
	type remoteEntry struct {
		file   geoindex.File
		target Target
	}
	remoteIndexes := make(map[string]geoindex.Index, len(p.opts.Targets))
	bestRemote := make(map[string]remoteEntry)
	for _, target := range p.opts.Targets {
		if cur, ok := p.fetchIndex(ctx, target); ok {
			remoteIndexes[target.Name] = cur
			for _, rf := range cur.Files {
				prev, exists := bestRemote[rf.Name]
				if !exists || rf.BuildEpoch > prev.file.BuildEpoch {
					bestRemote[rf.Name] = remoteEntry{file: rf, target: target}
				}
			}
		}
	}

	localByName := make(map[string]geoindex.File, len(files))
	for _, f := range files {
		localByName[f.Name] = f
	}
	var merged []geoindex.File
	carriedFrom := make(map[string]Target) // sha256 -> target already holding object
	keptRemoteCount := 0
	for _, spec := range geoindex.AllSpecs() {
		lf, hasLocal := localByName[spec.Name]
		re, hasRemote := bestRemote[spec.Name]
		switch {
		case hasLocal && hasRemote && !p.opts.AllowDowngrade && spec.Kind == "mmdb" && re.file.BuildEpoch > 0 && lf.BuildEpoch < re.file.BuildEpoch:
			p.log.Warn("refusing to downgrade mmdb; keeping newer remote artifact",
				"file", spec.Name,
				"local_epoch", lf.BuildEpoch,
				"remote_epoch", re.file.BuildEpoch,
				"remote_target", re.target.Name,
			)
			merged = append(merged, re.file)
			carriedFrom[re.file.SHA256] = re.target
			keptRemoteCount++
		case hasLocal:
			merged = append(merged, lf)
		case hasRemote:
			p.log.Warn("local artifact missing; carrying forward remote artifact",
				"file", spec.Name,
				"remote_epoch", re.file.BuildEpoch,
				"remote_target", re.target.Name,
			)
			merged = append(merged, re.file)
			carriedFrom[re.file.SHA256] = re.target
			keptRemoteCount++
		}
	}
	files = merged
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })

	contentHash := geoindex.ContentHash(files)
	idx := geoindex.Index{
		SchemaVersion: geoindex.SchemaVersion,
		Revision:      geoindex.FormatRevision(now, files),
		GeneratedAt:   now.Format(time.RFC3339),
		Files:         files,
	}
	if err := idx.Validate(p.prefix); err != nil {
		return Result{}, err
	}

	// Determine which targets actually need an update (skip no-op publishes unless Force).
	var pendingTargets []Target
	res := Result{Index: idx, KeptRemoteFiles: keptRemoteCount}
	for _, target := range p.opts.Targets {
		if !p.opts.Force {
			if cur, ok := remoteIndexes[target.Name]; ok && geoindex.ContentHash(cur.Files) == contentHash {
				p.log.Info("target already at current content; skipping", "target", target.Name, "revision", cur.Revision)
				res.Index.Revision = cur.Revision
				res.SkippedTargets++
				continue
			}
		}
		pendingTargets = append(pendingTargets, target)
	}
	if len(pendingTargets) == 0 {
		p.log.Info("all targets up to date; nothing to publish", "revision", res.Index.Revision, "files", len(files), "kept_remote", keptRemoteCount)
		return res, nil
	}

	body, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return Result{}, err
	}
	body = append(body, '\n')

	carriedBytes := make(map[string][]byte)
	for _, target := range pendingTargets {
		for _, f := range files {
			if localPath, ok := compressedPaths[f.SHA256]; ok {
				err := target.Store.PutFile(ctx, f.Object, localPath, "application/octet-stream", true)
				if err != nil {
					if ossclient.IsAlreadyExists(err) {
						res.SkippedObjects++
						continue
					}
					return Result{}, fmt.Errorf("upload object %s to %s: %w", f.Object, target.Name, err)
				}
				res.UploadedObjects++
				continue
			}
			// Carried-forward remote artifact: skip if this target already holds it,
			// otherwise replicate bytes from the source target that holds it.
			srcTarget, ok := carriedFrom[f.SHA256]
			if !ok {
				return Result{}, fmt.Errorf("missing artifact bytes for %s", f.Name)
			}
			if srcTarget.Name == target.Name {
				res.SkippedObjects++
				continue
			}
			raw, cached := carriedBytes[f.SHA256]
			if !cached {
				raw, err = srcTarget.Store.GetBytes(ctx, f.Object)
				if err != nil {
					return Result{}, fmt.Errorf("replicate carried object %s from %s: %w", f.Object, srcTarget.Name, err)
				}
				carriedBytes[f.SHA256] = raw
			}
			if err := target.Store.PutBytes(ctx, f.Object, raw, "application/octet-stream", true); err != nil {
				if ossclient.IsAlreadyExists(err) {
					res.SkippedObjects++
					continue
				}
				return Result{}, fmt.Errorf("replicate object %s to %s: %w", f.Object, target.Name, err)
			}
			res.UploadedObjects++
		}
	}

	historyKey := geoindex.HistoryKey(p.prefix, idx.Revision)
	indexKey := geoindex.IndexKey(p.prefix)
	for _, target := range pendingTargets {
		if err := target.Store.PutBytes(ctx, historyKey, body, "application/json", false); err != nil {
			return Result{}, fmt.Errorf("upload history %s to %s: %w", historyKey, target.Name, err)
		}
		if err := target.Store.PutBytes(ctx, indexKey, body, "application/json", false); err != nil {
			return Result{}, fmt.Errorf("upload index to %s: %w", target.Name, err)
		}
	}

	// Best-effort GC: delete unreferenced objects & history older than grace window.
	if p.opts.GCGraceDays >= 0 {
		cutoff := now.Add(-time.Duration(p.opts.GCGraceDays) * 24 * time.Hour)
		for _, target := range pendingTargets {
			deleted := p.pruneOld(ctx, target, idx, cutoff)
			res.DeletedObjects += deleted
		}
	}

	p.log.Info("geoip index published",
		"revision", idx.Revision,
		"files", len(files),
		"targets_updated", len(pendingTargets),
		"targets_skipped", res.SkippedTargets,
		"uploaded_objects", res.UploadedObjects,
		"skipped_objects", res.SkippedObjects,
		"deleted_objects", res.DeletedObjects,
	)
	return res, nil
}

// Rollback restores a previously published history snapshot to index.json across
// all targets after verifying that every referenced object still exists.
func (p *Publisher) Rollback(ctx context.Context, revision string) (geoindex.Index, error) {
	if err := geoindex.ValidateRevision(revision); err != nil {
		return geoindex.Index{}, fmt.Errorf("publisher: rollback %w", err)
	}
	historyKey := geoindex.HistoryKey(p.prefix, revision)
	body, err := p.opts.Targets[0].Store.GetBytes(ctx, historyKey)
	if err != nil {
		return geoindex.Index{}, fmt.Errorf("read history %s from %s: %w", historyKey, p.opts.Targets[0].Name, err)
	}
	var idx geoindex.Index
	if err := json.Unmarshal(body, &idx); err != nil {
		return geoindex.Index{}, fmt.Errorf("decode history %s: %w", historyKey, err)
	}
	if err := idx.Validate(p.prefix); err != nil {
		return geoindex.Index{}, fmt.Errorf("validate history %s: %w", historyKey, err)
	}
	if idx.Revision != revision {
		return geoindex.Index{}, fmt.Errorf("history revision mismatch: got %q want %q", idx.Revision, revision)
	}

	// Ensure every target still holds all objects referenced by the snapshot before switching index.json.
	for _, target := range p.opts.Targets {
		objs, err := target.Store.ListObjects(ctx, geoindex.ObjectsPrefix(p.prefix))
		if err != nil {
			return geoindex.Index{}, fmt.Errorf("list objects on %s: %w", target.Name, err)
		}
		present := make(map[string]bool, len(objs))
		for _, o := range objs {
			present[o.Key] = true
		}
		for _, f := range idx.Files {
			if !present[f.Object] {
				return geoindex.Index{}, fmt.Errorf("rollback blocked: missing object %s on %s", f.Object, target.Name)
			}
		}
	}

	indexKey := geoindex.IndexKey(p.prefix)
	for _, target := range p.opts.Targets {
		if err := target.Store.PutBytes(ctx, indexKey, body, "application/json", false); err != nil {
			return geoindex.Index{}, fmt.Errorf("write rollback index to %s: %w", target.Name, err)
		}
	}
	p.log.Info("geoip index rolled back", "revision", idx.Revision, "targets", len(p.opts.Targets))
	return idx, nil
}

func (p *Publisher) fetchIndex(ctx context.Context, target Target) (geoindex.Index, bool) {
	body, err := target.Store.GetBytes(ctx, geoindex.IndexKey(p.prefix))
	if err != nil {
		if !ossclient.IsNotFound(err) {
			p.log.Warn("read existing index failed; will publish", "target", target.Name, "error", err)
		}
		return geoindex.Index{}, false
	}
	var idx geoindex.Index
	if err := json.Unmarshal(body, &idx); err != nil {
		return geoindex.Index{}, false
	}
	if idx.Revision == "" || len(idx.Files) == 0 {
		return geoindex.Index{}, false
	}
	return idx, true
}

func (p *Publisher) pruneOld(ctx context.Context, target Target, current geoindex.Index, cutoff time.Time) int {
	keep := make(map[string]bool, len(current.Files)+1)
	for _, f := range current.Files {
		keep[f.Object] = true
	}
	keep[geoindex.HistoryKey(p.prefix, current.Revision)] = true

	deleted := 0
	for _, pfx := range []string{geoindex.ObjectsPrefix(p.prefix), geoindex.HistoryPrefix(p.prefix)} {
		objs, err := target.Store.ListObjects(ctx, pfx)
		if err != nil {
			p.log.Warn("gc list failed", "target", target.Name, "prefix", pfx, "error", err)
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
				p.log.Warn("gc delete failed", "target", target.Name, "key", obj.Key, "error", err)
				continue
			}
			deleted++
		}
	}
	return deleted
}

func readMMDBMeta(path string) (string, int64, error) {
	r, err := maxminddb.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer r.Close()
	return r.Metadata.DatabaseType, int64(r.Metadata.BuildEpoch), nil
}

func sha256File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func compressZstd(src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	zw, err := zstd.NewWriter(out, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return 0, err
	}
	if _, err := io.Copy(zw, in); err != nil {
		_ = zw.Close()
		return 0, err
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	if err := out.Sync(); err != nil {
		return 0, err
	}
	st, err := out.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}
