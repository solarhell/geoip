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

	"github.com/solarhell/geoip/internal/config"
	"github.com/solarhell/geoip/internal/ossclient"
	"github.com/solarhell/geoip/internal/publisher"
)

var version = "dev"

func main() {
	cfgPath := flag.String("config", envOr("GEOIP_PUBLISHER_CONFIG", "/etc/geoip/publisher.toml"), "publisher TOML config")
	checkConfig := flag.Bool("check-config", false, "validate config and exit")
	dryRun := flag.Bool("dry-run", false, "validate local artifacts and build index without uploading")
	force := flag.Bool("force", false, "publish even if remote generation matches")
	allowDowngrade := flag.Bool("allow-downgrade", false, "allow publishing MMDB files with older build_epoch than remote index")
	rollbackRev := flag.String("rollback", "", "restore a previous history revision (e.g. 20261230-58c6c234) as index.json across all targets")
	selectBestDir := flag.String("select-best", "", "select freshest valid DBs across subdirectories of this candidate dir into --data-dir and exit")
	dataDirFlag := flag.String("data-dir", "", "destination data directory for --select-best")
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
	if !*dryRun {
		for _, t := range cfg.Targets {
			akID, akSecret := os.Getenv(t.AccessKeyIDEnv), os.Getenv(t.AccessKeySecretEnv)
			if akID == "" || akSecret == "" {
				log.Error("missing OSS credentials env", "target", t.Name, "id_env", t.AccessKeyIDEnv, "secret_env", t.AccessKeySecretEnv)
				os.Exit(1)
			}
			store, err := ossclient.New(ossclient.Config{
				Region:          t.Region,
				Endpoint:        t.Endpoint,
				Bucket:          t.Bucket,
				AccessKeyID:     akID,
				AccessKeySecret: akSecret,
				UsePathStyle:    t.UsePathStyle,
				DisableSSL:      t.DisableSSL,
			})
			if err != nil {
				log.Error("init OSS target failed", "target", t.Name, "error", err)
				os.Exit(1)
			}
			targets = append(targets, publisher.Target{Name: t.Name, Store: store})
		}
	} else {
		targets = append(targets, publisher.Target{Name: "dry-run", Store: dryStore{}})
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

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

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

func envOr(k, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return fallback
}
