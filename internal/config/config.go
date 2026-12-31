// Package config loads and strictly validates TOML configuration for geoipd
// and geoip-publisher. Unknown keys are rejected to catch typos early.
package config

import (
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/BurntSushi/toml"
)

const (
	DefaultListenAddr      = "unix:///run/geoip/geoipd.sock"
	DefaultDataDir         = "/var/lib/geoip"
	DefaultPrefix          = ""
	DefaultSyncIntervalSec = 300
	DefaultGCGraceDays     = 7
)

type ServiceConfig struct {
	ListenAddr  string     `toml:"listen_addr"`
	MetricsAddr string     `toml:"metrics_addr"`
	DataDir     string     `toml:"data_dir"`
	Sync        SyncConfig `toml:"sync"`
}

type SyncConfig struct {
	Enabled            bool   `toml:"enabled"`
	IntervalSeconds    int    `toml:"interval_seconds"`
	Region             string `toml:"region"`
	Endpoint           string `toml:"endpoint"`
	Bucket             string `toml:"bucket"`
	Prefix             string `toml:"prefix"`
	AccessKeyIDEnv     string `toml:"access_key_id_env"`
	AccessKeySecretEnv string `toml:"access_key_secret_env"`
}

type PublisherConfig struct {
	DataDir     string            `toml:"data_dir"`
	Prefix      string            `toml:"prefix"`
	RequireCity *bool             `toml:"require_city"`
	GCGraceDays *int              `toml:"gc_grace_days"`
	Targets     []OSSTargetConfig `toml:"oss_targets"`
}

type OSSTargetConfig struct {
	Name               string `toml:"name"`
	Type               string `toml:"type"` // "oss" (default) | "s3" | "r2"
	Region             string `toml:"region"`
	Endpoint           string `toml:"endpoint"`
	Bucket             string `toml:"bucket"`
	AccessKeyIDEnv     string `toml:"access_key_id_env"`
	AccessKeySecretEnv string `toml:"access_key_secret_env"`
	UsePathStyle       bool   `toml:"use_path_style"`
	DisableSSL         bool   `toml:"disable_ssl"`
	EdgeShards         bool   `toml:"edge_shards"`
}

func DefaultService() ServiceConfig {
	return ServiceConfig{
		ListenAddr: DefaultListenAddr,
		DataDir:    DefaultDataDir,
		Sync: SyncConfig{
			IntervalSeconds:    DefaultSyncIntervalSec,
			Prefix:             DefaultPrefix,
			AccessKeyIDEnv:     "GEOIP_OSS_ACCESS_KEY_ID",
			AccessKeySecretEnv: "GEOIP_OSS_ACCESS_KEY_SECRET",
		},
	}
}

func LoadService(path string) (ServiceConfig, error) {
	cfg := DefaultService()
	if strings.TrimSpace(path) != "" {
		md, err := toml.DecodeFile(path, &cfg)
		if err != nil {
			return ServiceConfig{}, fmt.Errorf("decode service config %s: %w", path, err)
		}
		if err := rejectUndecoded(md); err != nil {
			return ServiceConfig{}, fmt.Errorf("service config %s: %w", path, err)
		}
	}
	if v := strings.TrimSpace(os.Getenv("GEOIP_LISTEN_ADDR")); v != "" {
		cfg.ListenAddr = v
	}
	cfg.ListenAddr = strings.TrimSpace(cfg.ListenAddr)
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = DefaultListenAddr
	}
	cfg.MetricsAddr = strings.TrimSpace(cfg.MetricsAddr)
	if cfg.MetricsAddr != "" {
		if err := validateLoopbackAddr(cfg.MetricsAddr); err != nil {
			return ServiceConfig{}, fmt.Errorf("invalid metrics_addr %q: %w", cfg.MetricsAddr, err)
		}
	}
	cfg.DataDir = strings.TrimSpace(cfg.DataDir)
	if cfg.DataDir == "" {
		cfg.DataDir = DefaultDataDir
	}
	if cfg.Sync.Enabled {
		if cfg.Sync.IntervalSeconds == 0 {
			cfg.Sync.IntervalSeconds = DefaultSyncIntervalSec
		}
		if cfg.Sync.IntervalSeconds < 10 {
			return ServiceConfig{}, fmt.Errorf("sync.interval_seconds must be >= 10 (got %d)", cfg.Sync.IntervalSeconds)
		}
		if strings.TrimSpace(cfg.Sync.Endpoint) == "" || strings.TrimSpace(cfg.Sync.Bucket) == "" {
			return ServiceConfig{}, fmt.Errorf("sync.endpoint and sync.bucket are required when sync.enabled=true")
		}
		cfg.Sync.Prefix = strings.Trim(strings.TrimSpace(cfg.Sync.Prefix), "/")
		if strings.TrimSpace(cfg.Sync.AccessKeyIDEnv) == "" {
			cfg.Sync.AccessKeyIDEnv = "GEOIP_OSS_ACCESS_KEY_ID"
		}
		if strings.TrimSpace(cfg.Sync.AccessKeySecretEnv) == "" {
			cfg.Sync.AccessKeySecretEnv = "GEOIP_OSS_ACCESS_KEY_SECRET"
		}
	}
	return cfg, nil
}

func LoadPublisher(path string) (PublisherConfig, error) {
	var cfg PublisherConfig
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return PublisherConfig{}, fmt.Errorf("decode publisher config %s: %w", path, err)
	}
	if err := rejectUndecoded(md); err != nil {
		return PublisherConfig{}, fmt.Errorf("publisher config %s: %w", path, err)
	}
	cfg.DataDir = strings.TrimSpace(cfg.DataDir)
	if cfg.DataDir == "" {
		cfg.DataDir = DefaultDataDir
	}
	cfg.Prefix = strings.Trim(strings.TrimSpace(cfg.Prefix), "/")
	if cfg.GCGraceDays != nil && *cfg.GCGraceDays < 0 {
		return PublisherConfig{}, fmt.Errorf("gc_grace_days must be >= 0 (got %d)", *cfg.GCGraceDays)
	}
	for i := range cfg.Targets {
		t := &cfg.Targets[i]
		if strings.TrimSpace(t.Name) == "" {
			t.Name = fmt.Sprintf("target-%d", i+1)
		}
		t.Type = strings.ToLower(strings.TrimSpace(t.Type))
		if t.Type == "" {
			t.Type = "oss"
		}
		switch t.Type {
		case "oss", "s3", "r2":
		default:
			return PublisherConfig{}, fmt.Errorf("oss_targets[%d] (%s): unsupported type %q (must be oss, s3, or r2)", i, t.Name, t.Type)
		}
		if strings.TrimSpace(t.Endpoint) == "" || strings.TrimSpace(t.Bucket) == "" {
			return PublisherConfig{}, fmt.Errorf("oss_targets[%d] (%s): endpoint and bucket are required", i, t.Name)
		}
		if strings.TrimSpace(t.AccessKeyIDEnv) == "" {
			t.AccessKeyIDEnv = "GEOIP_OSS_ACCESS_KEY_ID"
		}
		if strings.TrimSpace(t.AccessKeySecretEnv) == "" {
			t.AccessKeySecretEnv = "GEOIP_OSS_ACCESS_KEY_SECRET"
		}
	}
	return cfg, nil
}

func (c PublisherConfig) RequireCityOrDefault() bool {
	if c.RequireCity == nil {
		return true
	}
	return *c.RequireCity
}

func (c PublisherConfig) GCGraceDaysOrDefault() int {
	if c.GCGraceDays == nil {
		return DefaultGCGraceDays
	}
	return *c.GCGraceDays
}

func rejectUndecoded(md toml.MetaData) error {
	undecoded := md.Undecoded()
	if len(undecoded) == 0 {
		return nil
	}
	keys := make([]string, 0, len(undecoded))
	for _, k := range undecoded {
		keys = append(keys, k.String())
	}
	return fmt.Errorf("unknown config key(s): %s", strings.Join(keys, ", "))
}

func validateLoopbackAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if port == "" {
		return fmt.Errorf("missing port")
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("must bind to loopback address (e.g. 127.0.0.1:9089), got host %q", host)
	}
	return nil
}
