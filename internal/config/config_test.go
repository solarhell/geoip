package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempTOML(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "test.toml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadServiceValid(t *testing.T) {
	p := writeTempTOML(t, `
listen_addr = "unix:///run/solarhell/geoipd.sock"
metrics_addr = "127.0.0.1:9089"
data_dir = "/var/lib/geoip"

[sync]
enabled = true
interval_seconds = 300
region = "cn-hangzhou"
endpoint = "https://oss-cn-hangzhou-internal.aliyuncs.com"
bucket = "example-geoip"
`)
	cfg, err := LoadService(p)
	if err != nil {
		t.Fatalf("LoadService failed: %v", err)
	}
	if cfg.MetricsAddr != "127.0.0.1:9089" || cfg.Sync.IntervalSeconds != 300 || cfg.Sync.Prefix != "" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestLoadServiceRejectsUnknownAndLegacyKeys(t *testing.T) {
	p := writeTempTOML(t, `
listen_addr = "unix:///run/solarhell/geoipd.sock"
max_batch = 1000

[cluster]
enabled = false
`)
	_, err := LoadService(p)
	if err == nil || !strings.Contains(err.Error(), "unknown config key") {
		t.Fatalf("expected unknown key error, got %v", err)
	}
}

func TestLoadServiceRejectsNonLoopbackMetricsAddr(t *testing.T) {
	p := writeTempTOML(t, `metrics_addr = "0.0.0.0:9089"`)
	if _, err := LoadService(p); err == nil {
		t.Fatal("expected error for non-loopback metrics_addr")
	}
}

func TestLoadServiceRejectsInvalidSync(t *testing.T) {
	p := writeTempTOML(t, `
[sync]
enabled = true
interval_seconds = 5
endpoint = "https://oss-cn-hangzhou.aliyuncs.com"
bucket = "example-geoip"
`)
	if _, err := LoadService(p); err == nil {
		t.Fatal("expected error for interval_seconds < 10")
	}

	p2 := writeTempTOML(t, `
[sync]
enabled = true
`)
	if _, err := LoadService(p2); err == nil {
		t.Fatal("expected error for missing endpoint/bucket")
	}
}

func TestLoadPublisherValidAndStrict(t *testing.T) {
	p := writeTempTOML(t, `
data_dir = "/var/lib/geoip"
require_city = true
gc_grace_days = 7

[[oss_targets]]
name = "cn-hangzhou"
region = "cn-hangzhou"
endpoint = "https://oss-cn-hangzhou.aliyuncs.com"
bucket = "example-geoip"
`)
	cfg, err := LoadPublisher(p)
	if err != nil {
		t.Fatalf("LoadPublisher failed: %v", err)
	}
	if !cfg.RequireCityOrDefault() || cfg.GCGraceDaysOrDefault() != 7 || len(cfg.Targets) != 1 {
		t.Fatalf("unexpected publisher config: %+v", cfg)
	}

	bad := writeTempTOML(t, `sources_dir = "/var/lib/geoip"`)
	if _, err := LoadPublisher(bad); err == nil || !strings.Contains(err.Error(), "unknown config key") {
		t.Fatalf("expected strict unknown key error for legacy sources_dir, got %v", err)
	}
}
