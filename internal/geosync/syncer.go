// Package geosync pulls the GeoIP OSS index and content-addressed artifacts,
// verifies sha256/size and DB readability, atomically replaces local DB files,
// and exposes sync status for geoipd /status and /metrics.
package geosync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/solarhell/geoip/internal/geoindex"
	"github.com/solarhell/geoip/internal/provider"
)

const tempFilePrefix = ".geoip-sync-"

type Store interface {
	GetBytes(ctx context.Context, key string) ([]byte, error)
	Open(ctx context.Context, key string) (io.ReadCloser, error)
}

type Options struct {
	Store    Store
	Prefix   string
	Bucket   string
	DataDir  string
	Validate func(logicalName, path string) error // defaults to provider.ValidateFile
	Logger   *slog.Logger
}

type Status struct {
	Enabled             bool   `json:"enabled"`
	Bucket              string `json:"bucket,omitempty"`
	Revision            string `json:"revision,omitempty"`
	Files               int    `json:"files"`
	LastChecked         string `json:"last_checked,omitempty"`
	LastSuccess         string `json:"last_success,omitempty"`
	LastSuccessUnix     int64  `json:"-"`
	LastError           string `json:"last_error,omitempty"`
	ConsecutiveFailures int64  `json:"consecutive_failures"`
}

type Syncer struct {
	store    Store
	prefix   string
	dataDir  string
	paths    map[string]string
	validate func(logicalName, path string) error
	log      *slog.Logger

	mu          sync.Mutex
	status      Status
	localSHA    map[string]string
	initialized bool
	loadedRev   string
}

func New(opts Options) (*Syncer, error) {
	if opts.Store == nil {
		return nil, fmt.Errorf("geosync: store is required")
	}
	if strings.TrimSpace(opts.DataDir) == "" {
		return nil, fmt.Errorf("geosync: data dir is required")
	}
	prefix := geoindex.NormalizePrefix(opts.Prefix)
	validate := opts.Validate
	if validate == nil {
		validate = provider.ValidateFile
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	cleanupStaleTempFiles(opts.DataDir, log)
	return &Syncer{
		store:    opts.Store,
		prefix:   prefix,
		dataDir:  opts.DataDir,
		paths:    geoindex.Paths(opts.DataDir),
		validate: validate,
		log:      log,
		status:   Status{Enabled: true, Bucket: opts.Bucket},
		localSHA: map[string]string{},
	}, nil
}

func (s *Syncer) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *Syncer) Revision() string { return s.Status().Revision }

// MarkLoaded records that the currently synced revision has been loaded into the Resolver.
func (s *Syncer) MarkLoaded() {
	s.mu.Lock()
	s.loadedRev = s.status.Revision
	s.mu.Unlock()
}

// SyncOnce fetches index.json, downloads, verifies sha256/size and DB readability
// for changed authoritative artifacts, atomically swaps them into place, and
// reports whether the caller should reload providers.
func (s *Syncer) SyncOnce(ctx context.Context) (bool, error) {
	now := time.Now().UTC()
	s.mu.Lock()
	s.status.LastChecked = now.Format(time.RFC3339)
	initialized := s.initialized
	s.mu.Unlock()

	fail := func(err error) (bool, error) {
		s.mu.Lock()
		s.status.LastError = err.Error()
		s.status.ConsecutiveFailures++
		s.mu.Unlock()
		return false, err
	}

	body, err := s.store.GetBytes(ctx, geoindex.IndexKey(s.prefix))
	if err != nil {
		return fail(fmt.Errorf("fetch index: %w", err))
	}
	var idx geoindex.Index
	if err := json.Unmarshal(body, &idx); err != nil {
		return fail(fmt.Errorf("decode index: %w", err))
	}
	if err := idx.Validate(s.prefix); err != nil {
		return fail(fmt.Errorf("validate index: %w", err))
	}

	// Forward-compatible: select only known authoritative artifacts; ignore extra files.
	files := make([]geoindex.File, 0, len(idx.Files))
	for _, f := range idx.Files {
		if _, known := s.paths[f.Name]; !known {
			s.log.Debug("ignoring unknown file in index", "file", f.Name)
			continue
		}
		if _, err := geoindex.CleanObject(s.prefix, f.Object); err != nil {
			return fail(err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		return fail(fmt.Errorf("index contains no authoritative geoip files"))
	}

	if !initialized {
		local := make(map[string]string, len(files))
		for _, f := range files {
			if sum, size, err := sha256FileIfExists(s.paths[f.Name]); err == nil && size == f.Size {
				local[f.Name] = sum
			}
		}
		s.mu.Lock()
		s.localSHA = local
		s.initialized = true
		s.mu.Unlock()
	}

	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return fail(fmt.Errorf("mkdir %s: %w", s.dataDir, err))
	}

	type staged struct {
		name  string
		tmp   string
		final string
		sha   string
	}
	var pending []staged
	cleanup := func() {
		for _, st := range pending {
			_ = os.Remove(st.tmp)
		}
	}

	for _, f := range files {
		finalPath := s.paths[f.Name]
		s.mu.Lock()
		have := s.localSHA[f.Name]
		s.mu.Unlock()
		if have == f.SHA256 {
			if _, size, err := sha256FileIfExists(finalPath); err == nil && size == f.Size {
				continue
			}
		}
		tmp, err := downloadVerified(ctx, s.store, f, s.dataDir)
		if err != nil {
			cleanup()
			return fail(fmt.Errorf("download %s: %w", f.Name, err))
		}
		if err := s.validate(f.Name, tmp); err != nil {
			_ = os.Remove(tmp)
			cleanup()
			return fail(fmt.Errorf("validate %s: %w", f.Name, err))
		}
		pending = append(pending, staged{name: f.Name, tmp: tmp, final: finalPath, sha: f.SHA256})
	}

	changedFiles := false
	if len(pending) > 0 {
		for i, st := range pending {
			if err := os.Rename(st.tmp, st.final); err != nil {
				for _, rem := range pending[i:] {
					_ = os.Remove(rem.tmp)
				}
				return fail(fmt.Errorf("activate %s: %w", st.final, err))
			}
		}
		changedFiles = true
		s.mu.Lock()
		for _, st := range pending {
			s.localSHA[st.name] = st.sha
		}
		s.mu.Unlock()
	}

	doneAt := time.Now().UTC()
	s.mu.Lock()
	s.status.Revision = idx.Revision
	s.status.Files = len(files)
	s.status.LastSuccess = doneAt.Format(time.RFC3339)
	s.status.LastSuccessUnix = doneAt.Unix()
	s.status.LastError = ""
	s.status.ConsecutiveFailures = 0
	shouldReload := changedFiles || (s.loadedRev != "" && s.loadedRev != idx.Revision)
	s.mu.Unlock()

	if shouldReload {
		s.log.Info("geoip artifacts updated", "revision", idx.Revision, "files", len(files), "downloaded", len(pending))
	} else {
		s.log.Debug("geoip index unchanged", "revision", idx.Revision, "files", len(files))
	}
	return shouldReload, nil
}

// Run polls SyncOnce on interval (with +/-10% jitter) and invokes onChanged when
// local artifacts change or a previous reload still needs to be retried.
func (s *Syncer) Run(ctx context.Context, interval time.Duration, onChanged func() error) {
	if interval <= 0 {
		interval = 300 * time.Second
	}
	for {
		wait := jitterInterval(interval)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		changed, err := s.SyncOnce(ctx)
		if err != nil {
			s.log.Warn("geoip sync failed", "error", err)
			continue
		}
		if !changed {
			continue
		}
		if err := onChanged(); err != nil {
			s.mu.Lock()
			s.status.LastError = "reload: " + err.Error()
			s.status.ConsecutiveFailures++
			s.mu.Unlock()
			s.log.Error("geoip reload failed", "error", err)
			continue
		}
		s.MarkLoaded()
		s.log.Info("geoip reloaded", "revision", s.Revision())
	}
}

func jitterInterval(base time.Duration) time.Duration {
	if base < 10*time.Millisecond {
		return base
	}
	spread := base / 5 // +/-10%
	return base - spread/2 + time.Duration(rand.Int64N(int64(spread)+1))
}

func cleanupStaleTempFiles(dir string, log *slog.Logger) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), tempFilePrefix) {
			p := filepath.Join(dir, e.Name())
			if err := os.Remove(p); err == nil {
				log.Info("removed stale sync temp file", "path", p)
			}
		}
	}
}

func downloadVerified(ctx context.Context, store Store, f geoindex.File, dir string) (string, error) {
	rc, err := store.Open(ctx, f.Object)
	if err != nil {
		return "", err
	}
	defer rc.Close()

	tmp, err := os.CreateTemp(dir, tempFilePrefix+"*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	zr, err := zstd.NewReader(rc, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
	if err != nil {
		return "", err
	}
	defer zr.Close()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), zr)
	if err != nil {
		return "", err
	}
	if n != f.Size {
		return "", fmt.Errorf("size mismatch: got %d want %d", n, f.Size)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if sum != f.SHA256 {
		return "", fmt.Errorf("sha256 mismatch: got %s want %s", sum, f.SHA256)
	}
	if err := tmp.Sync(); err != nil {
		return "", err
	}
	if err := tmp.Chmod(0o644); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	ok = true
	return tmpPath, nil
}

func sha256FileIfExists(path string) (string, int64, error) {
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
