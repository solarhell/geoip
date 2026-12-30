package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/solarhell/geoip/internal/config"
	"github.com/solarhell/geoip/internal/geosync"
	"github.com/solarhell/geoip/internal/ossclient"
	"github.com/solarhell/geoip/internal/provider"
	"github.com/solarhell/geoip/internal/resolver"
	"github.com/solarhell/geoip/internal/server"
)

var version = "dev"

func main() {
	cfgPath := flag.String("config", envOr("GEOIP_CONFIG", "/etc/geoip/service.toml"), "path to service TOML config")
	checkConfig := flag.Bool("check-config", false, "validate config and exit")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.LoadService(*cfgPath)
	if err != nil {
		log.Error("load config failed", "path", *cfgPath, "error", err)
		os.Exit(1)
	}
	if *checkConfig {
		log.Info("config valid", "path", *cfgPath, "listen_addr", cfg.ListenAddr, "metrics_addr", cfg.MetricsAddr, "data_dir", cfg.DataDir, "sync_enabled", cfg.Sync.Enabled)
		return
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()

	var syncer *geosync.Syncer
	if cfg.Sync.Enabled {
		store, err := ossclient.New(ossclient.Config{
			Region:          cfg.Sync.Region,
			Endpoint:        cfg.Sync.Endpoint,
			Bucket:          cfg.Sync.Bucket,
			AccessKeyID:     os.Getenv(cfg.Sync.AccessKeyIDEnv),
			AccessKeySecret: os.Getenv(cfg.Sync.AccessKeySecretEnv),
		})
		if err != nil {
			log.Error("init sync OSS client failed", "error", err)
			os.Exit(1)
		}
		syncer, err = geosync.New(geosync.Options{
			Store:   store,
			Prefix:  cfg.Sync.Prefix,
			Bucket:  cfg.Sync.Bucket,
			DataDir: cfg.DataDir,
			Logger:  log,
		})
		if err != nil {
			log.Error("init syncer failed", "error", err)
			os.Exit(1)
		}
		initCtx, initCancel := context.WithTimeout(rootCtx, 30*time.Second)
		if changed, err := syncer.SyncOnce(initCtx); err != nil {
			log.Warn("initial geoip sync failed; using local files if present", "error", err)
		} else if changed {
			log.Info("initial geoip sync updated local files", "revision", syncer.Revision())
		}
		initCancel()
	}

	providers, notes, err := provider.LoadDir(cfg.DataDir)
	if err != nil {
		log.Error("load geoip sources failed", "data_dir", cfg.DataDir, "error", err)
		os.Exit(1)
	}
	res := resolver.New(providers, notes)
	defer res.Close()
	for _, note := range notes {
		log.Warn("source skipped", "note", note)
	}
	for _, src := range res.Sources() {
		log.Info("source loaded", "name", src.Name, "format", src.Format, "edition", src.Edition, "epoch", src.BuildEpoch)
	}
	if syncer != nil {
		syncer.MarkLoaded()
	}

	srv := server.New(res, server.Options{Sync: syncer, Version: version, Logger: log})
	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ln, ownedSockPath, err := listenPrimary(cfg.ListenAddr)
	if err != nil {
		log.Error("listen failed", "addr", cfg.ListenAddr, "error", err)
		os.Exit(1)
	}
	go func() {
		log.Info("geoipd listening", "addr", ln.Addr().String(), "version", version)
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server error", "error", err)
			os.Exit(1)
		}
	}()

	var metricsSrv *http.Server
	if cfg.MetricsAddr != "" {
		mln, err := net.Listen("tcp", cfg.MetricsAddr)
		if err != nil {
			log.Error("listen metrics_addr failed", "addr", cfg.MetricsAddr, "error", err)
			os.Exit(1)
		}
		metricsSrv = &http.Server{
			Handler:           srv.ObservabilityHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			log.Info("geoipd metrics listening", "addr", mln.Addr().String())
			if err := metricsSrv.Serve(mln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("metrics server error", "error", err)
				os.Exit(1)
			}
		}()
	}

	reload := func() error {
		newSet, newNotes, err := provider.LoadDir(cfg.DataDir)
		if err != nil {
			return err
		}
		if newSet.LoadedCount() == 0 {
			newSet.Close()
			return errors.New("no geoip sources loaded after reload")
		}
		res.Reload(newSet, newNotes)
		for _, note := range newNotes {
			log.Warn("source skipped after reload", "note", note)
		}
		return nil
	}

	if syncer != nil {
		go syncer.Run(rootCtx, time.Duration(cfg.Sync.IntervalSeconds)*time.Second, reload)
	}

	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, syscall.SIGHUP)
	go func() {
		for {
			select {
			case <-rootCtx.Done():
				return
			case <-sighup:
				log.Info("received SIGHUP; reloading local geoip sources")
				if err := reload(); err != nil {
					log.Error("manual reload failed", "error", err)
				} else {
					log.Info("manual reload succeeded", "sources_loaded", res.LoadedCount())
				}
			}
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	rootCancel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
	if metricsSrv != nil {
		_ = metricsSrv.Shutdown(ctx)
	}
	if ownedSockPath != "" {
		_ = os.Remove(ownedSockPath)
	}
	log.Info("geoipd stopped")
}

// listenPrimary supports systemd socket activation (LISTEN_FDS=1), unix:// sockets,
// and plain TCP addresses. ownedSockPath is non-empty only when geoipd created the
// Unix socket itself and is responsible for removing it on shutdown.
func listenPrimary(addr string) (net.Listener, string, error) {
	if os.Getenv("LISTEN_FDS") == "1" && os.Getenv("LISTEN_PID") == strconv.Itoa(os.Getpid()) {
		f := os.NewFile(3, "geoipd.socket")
		ln, err := net.FileListener(f)
		if err != nil {
			return nil, "", err
		}
		return ln, "", nil
	}
	if strings.HasPrefix(addr, "unix://") || strings.HasPrefix(addr, "/") {
		path := strings.TrimPrefix(addr, "unix://")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, "", err
		}
		_ = os.Remove(path)
		ln, err := net.Listen("unix", path)
		if err != nil {
			return nil, "", err
		}
		_ = os.Chmod(path, 0o660)
		return ln, path, nil
	}
	ln, err := net.Listen("tcp", addr)
	return ln, "", err
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
