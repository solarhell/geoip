package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/solarhell/geoip/internal/cfr2client"
	"github.com/solarhell/geoip/internal/config"
	"github.com/solarhell/geoip/internal/edgeshard"
	"github.com/solarhell/geoip/internal/ossclient"
	"github.com/solarhell/geoip/internal/publisher"
	"github.com/solarhell/geoip/internal/s3client"
)

var version = "dev"

func main() {
	cfgPath := flag.String("config", envOr("GEOIP_PUBLISHER_CONFIG", "/etc/geoip/publisher.toml"), "publisher TOML config")
	checkConfig := flag.Bool("check-config", false, "validate config and exit")
	dryRun := flag.Bool("dry-run", false, "validate local artifacts and build index/shards without uploading")
	force := flag.Bool("force", false, "publish even if remote generation matches")
	allowDowngrade := flag.Bool("allow-downgrade", false, "allow publishing MMDB files with older build_epoch than remote index")
	rollbackRev := flag.String("rollback", "", "restore a previous history revision (e.g. 20261230-58c6c234) as index.json across all targets")
	selectBestDir := flag.String("select-best", "", "select freshest valid DBs across subdirectories of this candidate dir into --data-dir and exit")
	dataDirFlag := flag.String("data-dir", "", "data directory override (required for --select-best and --publish-edge-r2)")
	publishEdgeR2 := flag.Bool("publish-edge-r2", false, "compile and publish GEOS v1 edge shards directly to Cloudflare R2 / S3 using R2_* or CLOUDFLARE_* env vars (no publisher.toml required)")
	edgeOutDir := flag.String("edge-out-dir", "", "optional local directory to write compiled GEOS v1 edge shards (with --publish-edge-r2)")
	edgeShardsFlag := flag.Bool("edge-shards", false, "also compile and publish GEOS v1 edge shards to configured publisher.toml targets")
	edgePrefix := flag.String("edge-prefix", envOr("R2_EDGE_PREFIX", edgeshard.DefaultEdgePrefix), "object prefix for GEOS v1 edge shards (default edge/v1)")
	gcGraceDaysFlag := flag.Int("gc-grace-days", config.DefaultGCGraceDays, "retention grace window in days for unreferenced edge shards in --publish-edge-r2 mode")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if candRoot := strings.TrimSpace(*selectBestDir); candRoot != "" {
		outDir := strings.TrimSpace(*dataDirFlag)
		if outDir == "" {
			log.Error("--select-best requires --data-dir")
			os.Exit(1)
		}
		entries, err := os.ReadDir(candRoot)
		if err != nil {
			log.Error("read candidates dir failed", "dir", candRoot, "error", err)
			os.Exit(1)
		}
		var dirs []string
		for _, e := range entries {
			if e.IsDir() {
				dirs = append(dirs, filepath.Join(candRoot, e.Name()))
			}
		}
		sort.Strings(dirs)
		selected, err := publisher.SelectBestCandidates(publisher.SelectBestOptions{
			CandidateDirs: dirs,
			OutDir:        outDir,
			Logger:        log,
		})
		if err != nil {
			log.Error("select-best failed", "error", err)
			os.Exit(1)
		}
		log.Info("select-best complete", "candidates", len(dirs), "selected", len(selected), "out_dir", outDir)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Standalone pure-Cloudflare R2 / S3 edge-shard publish mode (zero publisher.toml required).
	if *publishEdgeR2 {
		dataDir := strings.TrimSpace(*dataDirFlag)
		if dataDir == "" {
			dataDir = envOr("GEOIP_DIR", config.DefaultDataDir)
		}
		var edgeTargets []edgeshard.Target
		if *dryRun {
			edgeTargets = append(edgeTargets, edgeshard.Target{Name: "dry-run-r2", Store: dryStore{}})
		} else if outDir := strings.TrimSpace(*edgeOutDir); outDir != "" {
			edgeTargets = append(edgeTargets, edgeshard.Target{Name: "local-dir", Store: localDirStore{root: outDir}})
		} else {
			bucket := envOr("R2_BUCKET", "geoip-edge-data")
			ak := strings.TrimSpace(os.Getenv("R2_ACCESS_KEY_ID"))
			sk := strings.TrimSpace(os.Getenv("R2_SECRET_ACCESS_KEY"))
			acct := envOr("R2_ACCOUNT_ID", os.Getenv("CLOUDFLARE_ACCOUNT_ID"))
			cfToken := strings.TrimSpace(os.Getenv("CLOUDFLARE_API_TOKEN"))

			if ak != "" && sk != "" {
				endpoint := strings.TrimSpace(os.Getenv("R2_ENDPOINT"))
				if endpoint == "" && acct != "" {
					endpoint = fmt.Sprintf("https://%s.r2.cloudflarestorage.com", acct)
				}
				region := envOr("R2_REGION", "auto")
				store, err := s3client.New(s3client.Config{
					Endpoint:        endpoint,
					Region:          region,
					Bucket:          bucket,
					AccessKeyID:     ak,
					AccessKeySecret: sk,
				})
				if err != nil {
					log.Error("init R2/S3 edge target failed", "error", err)
					os.Exit(1)
				}
				edgeTargets = append(edgeTargets, edgeshard.Target{Name: "r2-s3", Store: store})
			} else if cfToken != "" && acct != "" {
				store, err := cfr2client.New(cfr2client.Config{
					AccountID: acct,
					Bucket:    bucket,
					APIToken:  cfToken,
				})
				if err != nil {
					log.Error("init Cloudflare R2 REST edge target failed", "error", err)
					os.Exit(1)
				}
				edgeTargets = append(edgeTargets, edgeshard.Target{Name: "r2-api", Store: store})
			} else {
				log.Error("missing R2 credentials: set either (R2_ACCESS_KEY_ID + R2_SECRET_ACCESS_KEY + R2_ACCOUNT_ID/R2_ENDPOINT) or (CLOUDFLARE_API_TOKEN + CLOUDFLARE_ACCOUNT_ID)")
				os.Exit(1)
			}
		}

		res, err := edgeshard.Publish(ctx, edgeshard.PublishOptions{
			DataDir:     dataDir,
			Prefix:      *edgePrefix,
			Targets:     edgeTargets,
			GCGraceDays: *gcGraceDaysFlag,
			Force:       *force || *dryRun,
			Logger:      log,
		})
		if err != nil {
			log.Error("publish edge shards failed", "error", err)
			os.Exit(1)
		}
		log.Info("edge-r2 publish complete",
			"revision", res.Manifest.Revision,
			"total_shards", res.TotalShards,
			"uploaded_shards", res.UploadedShards,
			"skipped_shards", res.SkippedShards,
			"v4_ranges", res.V4Ranges,
			"v6_ranges", res.V6Ranges,
			"deleted_objects", res.DeletedObjects,
			"dry_run", *dryRun,
		)
		return
	}

	cfg, err := config.LoadPublisher(*cfgPath)
	if err != nil {
		log.Error("load publisher config failed", "path", *cfgPath, "error", err)
		os.Exit(1)
	}
	if d := strings.TrimSpace(*dataDirFlag); d != "" {
		cfg.DataDir = d
	}
	if !*dryRun && len(cfg.Targets) == 0 {
		log.Error("publisher config has no oss_targets")
		os.Exit(1)
	}
	if *checkConfig {
		log.Info("publisher config valid", "path", *cfgPath, "data_dir", cfg.DataDir, "prefix", cfg.Prefix, "targets", len(cfg.Targets), "gc_grace_days", cfg.GCGraceDaysOrDefault(), "version", version)
		return
	}
	if *dryRun && strings.TrimSpace(*rollbackRev) != "" {
		log.Error("--dry-run cannot be combined with --rollback")
		os.Exit(1)
	}

	var targets []publisher.Target
	var edgeTargets []edgeshard.Target
	if !*dryRun {
		for _, t := range cfg.Targets {
			akID, akSecret := os.Getenv(t.AccessKeyIDEnv), os.Getenv(t.AccessKeySecretEnv)
			if akID == "" || akSecret == "" {
				log.Error("missing OSS/S3 credentials env", "target", t.Name, "id_env", t.AccessKeyIDEnv, "secret_env", t.AccessKeySecretEnv)
				os.Exit(1)
			}
			var store ossclient.Store
			switch t.Type {
			case "s3", "r2":
				store, err = s3client.New(s3client.Config{
					Region:          t.Region,
					Endpoint:        t.Endpoint,
					Bucket:          t.Bucket,
					AccessKeyID:     akID,
					AccessKeySecret: akSecret,
				})
			default:
				store, err = ossclient.New(ossclient.Config{
					Region:          t.Region,
					Endpoint:        t.Endpoint,
					Bucket:          t.Bucket,
					AccessKeyID:     akID,
					AccessKeySecret: akSecret,
					UsePathStyle:    t.UsePathStyle,
					DisableSSL:      t.DisableSSL,
				})
			}
			if err != nil {
				log.Error("init storage target failed", "target", t.Name, "type", t.Type, "error", err)
				os.Exit(1)
			}
			targets = append(targets, publisher.Target{Name: t.Name, Store: store})
			if t.EdgeShards || *edgeShardsFlag {
				edgeTargets = append(edgeTargets, edgeshard.Target{Name: t.Name, Store: store})
			}
		}
	} else {
		targets = append(targets, publisher.Target{Name: "dry-run", Store: dryStore{}})
		if *edgeShardsFlag {
			edgeTargets = append(edgeTargets, edgeshard.Target{Name: "dry-run", Store: dryStore{}})
		}
	}

	pub, err := publisher.New(publisher.Options{
		DataDir:        cfg.DataDir,
		Prefix:         cfg.Prefix,
		Targets:        targets,
		RequireCity:    cfg.RequireCityOrDefault(),
		GCGraceDays:    cfg.GCGraceDaysOrDefault(),
		Force:          *force || *dryRun,
		AllowDowngrade: *allowDowngrade,
		Logger:         log,
	})
	if err != nil {
		log.Error("publisher init failed", "error", err)
		os.Exit(1)
	}

	if rev := strings.TrimSpace(*rollbackRev); rev != "" {
		idx, err := pub.Rollback(ctx, rev)
		if err != nil {
			log.Error("rollback failed", "revision", rev, "error", err)
			os.Exit(1)
		}
		log.Info("rollback complete", "revision", idx.Revision, "files", len(idx.Files))
		return
	}

	res, err := pub.Publish(ctx)
	if err != nil {
		log.Error("publish failed", "error", err)
		os.Exit(1)
	}
	log.Info("publish complete",
		"revision", res.Index.Revision,
		"files", len(res.Index.Files),
		"uploaded_objects", res.UploadedObjects,
		"skipped_objects", res.SkippedObjects,
		"skipped_targets", res.SkippedTargets,
		"deleted_objects", res.DeletedObjects,
		"kept_remote_files", res.KeptRemoteFiles,
		"dry_run", *dryRun,
	)

	if len(edgeTargets) > 0 {
		pfx := *edgePrefix
		if cfg.Prefix != "" && pfx == edgeshard.DefaultEdgePrefix {
			pfx = strings.Trim(cfg.Prefix, "/") + "/" + edgeshard.DefaultEdgePrefix
		}
		edgeRes, err := edgeshard.Publish(ctx, edgeshard.PublishOptions{
			DataDir:     cfg.DataDir,
			Prefix:      pfx,
			Targets:     edgeTargets,
			GCGraceDays: cfg.GCGraceDaysOrDefault(),
			Force:       *force || *dryRun,
			Logger:      log,
		})
		if err != nil {
			log.Error("publish edge shards failed", "error", err)
			os.Exit(1)
		}
		log.Info("edge shards publish complete",
			"revision", edgeRes.Manifest.Revision,
			"total_shards", edgeRes.TotalShards,
			"uploaded_shards", edgeRes.UploadedShards,
			"skipped_shards", edgeRes.SkippedShards,
			"v4_ranges", edgeRes.V4Ranges,
			"v6_ranges", edgeRes.V6Ranges,
		)
	}
}

type dryStore struct{}

func (dryStore) PutBytes(context.Context, string, []byte, string, bool) error { return nil }
func (dryStore) PutFile(context.Context, string, string, string, bool) error  { return nil }
func (dryStore) GetBytes(context.Context, string) ([]byte, error)             { return nil, os.ErrNotExist }
func (dryStore) Open(context.Context, string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("dry-run")
}
func (dryStore) ListObjects(context.Context, string) ([]ossclient.ObjectInfo, error) { return nil, nil }
func (dryStore) DeleteObject(context.Context, string) error                          { return nil }

type localDirStore struct{ root string }

func (l localDirStore) fullPath(key string) string {
	return filepath.Join(l.root, filepath.FromSlash(key))
}

func (l localDirStore) PutBytes(_ context.Context, key string, body []byte, _ string, _ bool) error {
	p := l.fullPath(key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, body, 0o644)
}

func (l localDirStore) PutFile(ctx context.Context, key, filePath, contentType string, forbidOverwrite bool) error {
	b, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	return l.PutBytes(ctx, key, b, contentType, forbidOverwrite)
}

func (l localDirStore) GetBytes(_ context.Context, key string) ([]byte, error) {
	return os.ReadFile(l.fullPath(key))
}

func (l localDirStore) Open(_ context.Context, key string) (io.ReadCloser, error) {
	return os.Open(l.fullPath(key))
}

func (l localDirStore) ListObjects(_ context.Context, prefix string) ([]ossclient.ObjectInfo, error) {
	var out []ossclient.ObjectInfo
	_ = filepath.WalkDir(l.root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(l.root, p)
		if err != nil {
			return nil
		}
		key := filepath.ToSlash(rel)
		if strings.HasPrefix(key, prefix) {
			info, _ := d.Info()
			var sz int64
			if info != nil {
				sz = info.Size()
			}
			out = append(out, ossclient.ObjectInfo{Key: key, Size: sz})
		}
		return nil
	})
	return out, nil
}

func (l localDirStore) DeleteObject(_ context.Context, key string) error {
	return os.Remove(l.fullPath(key))
}

func envOr(k, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return fallback
}
