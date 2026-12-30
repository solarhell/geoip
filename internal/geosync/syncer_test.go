package geosync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/solarhell/geoip/internal/geoindex"
	"github.com/solarhell/geoip/internal/ossclient"
	"github.com/solarhell/geoip/internal/publisher"
)

type memStore struct {
	objects map[string][]byte
	tamper  bool
}

func newMemStore() *memStore { return &memStore{objects: map[string][]byte{}} }

func (m *memStore) PutBytes(_ context.Context, key string, body []byte, _ string, forbid bool) error {
	if _, ok := m.objects[key]; ok && forbid {
		return ossclient.ErrAlreadyExistsForTest()
	}
	m.objects[key] = append([]byte(nil), body...)
	return nil
}

func (m *memStore) PutFile(_ context.Context, key, path, _ string, forbid bool) error {
	if _, ok := m.objects[key]; ok && forbid {
		return ossclient.ErrAlreadyExistsForTest()
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	m.objects[key] = b
	return nil
}

func (m *memStore) GetBytes(_ context.Context, key string) ([]byte, error) {
	b, ok := m.objects[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), b...), nil
}

func (m *memStore) Open(_ context.Context, key string) (io.ReadCloser, error) {
	b, ok := m.objects[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	if m.tamper && len(b) > 0 {
		cp := append([]byte(nil), b...)
		cp[len(cp)/2] ^= 0xff
		return io.NopCloser(bytes.NewReader(cp)), nil
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), b...))), nil
}

func (m *memStore) ListObjects(_ context.Context, prefix string) ([]ossclient.ObjectInfo, error) {
	var out []ossclient.ObjectInfo
	for k, v := range m.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, ossclient.ObjectInfo{Key: k, Size: int64(len(v)), LastModified: time.Now().UTC()})
		}
	}
	return out, nil
}

func (m *memStore) DeleteObject(_ context.Context, key string) error {
	delete(m.objects, key)
	return nil
}

func noopValidate(string, string) error { return nil }

func setupPublished(t *testing.T, content string) (*memStore, *publisher.Publisher, string) {
	t.Helper()
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "ip2region_v4.xdb"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	store := newMemStore()
	pub, err := publisher.New(publisher.Options{
		DataDir:     srcDir,
		Prefix:      "",
		Targets:     []publisher.Target{{Name: "test", Store: store}},
		GCGraceDays: 7,
		Validate:    noopValidate,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := pub.Publish(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return store, pub, res.Index.Revision
}

func TestSyncOnceDownloadsVerifiesAndCleansTempFiles(t *testing.T) {
	store, _, rev := setupPublished(t, "v4-data")
	outDir := t.TempDir()
	staleTmp := filepath.Join(outDir, ".geoip-sync-stale")
	if err := os.WriteFile(staleTmp, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := New(Options{Store: store, Prefix: "", Bucket: "example-geoip", DataDir: outDir, Validate: noopValidate})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("expected stale temp file to be cleaned on startup")
	}

	changed, err := s.SyncOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !changed || s.Status().Revision != rev || s.Status().ConsecutiveFailures != 0 {
		t.Fatalf("unexpected status: changed=%v st=%+v", changed, s.Status())
	}
	b, err := os.ReadFile(filepath.Join(outDir, "ip2region_v4.xdb"))
	if err != nil || string(b) != "v4-data" {
		t.Fatalf("unexpected synced file: %q err=%v", b, err)
	}

	s.MarkLoaded()
	changed, err = s.SyncOnce(context.Background())
	if err != nil || changed {
		t.Fatalf("expected unchanged sync, got changed=%v err=%v", changed, err)
	}
}

func TestSyncIgnoresUnknownFilesInIndex(t *testing.T) {
	store, _, _ := setupPublished(t, "v4-data")
	var idx geoindex.Index
	if err := json.Unmarshal(store.objects["index.json"], &idx); err != nil {
		t.Fatal(err)
	}
	// Inject a future optional artifact into index.json; v2 syncer must ignore it.
	extra := idx.Files[0]
	extra.Name = "future-optional.mmdb"
	idx.Files = append(idx.Files, extra)
	body, _ := json.Marshal(idx)
	store.objects["index.json"] = body

	outDir := t.TempDir()
	s, err := New(Options{Store: store, Prefix: "", Bucket: "test", DataDir: outDir, Validate: noopValidate})
	if err != nil {
		t.Fatal(err)
	}
	changed, err := s.SyncOnce(context.Background())
	if err != nil || !changed {
		t.Fatalf("expected forward-compatible sync, got changed=%v err=%v", changed, err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "future-optional.mmdb")); !os.IsNotExist(err) {
		t.Fatal("unknown file should not be written")
	}
}

func TestSyncRejectsTamperedOrInvalidDBAndPreservesOldFile(t *testing.T) {
	store, _, _ := setupPublished(t, "new-data")
	outDir := t.TempDir()
	target := filepath.Join(outDir, "ip2region_v4.xdb")
	if err := os.WriteFile(target, []byte("old-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Tampered zstd payload rejected by sha256/zstd check.
	store.tamper = true
	s, err := New(Options{Store: store, Prefix: "", Bucket: "test", DataDir: outDir, Validate: noopValidate})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncOnce(context.Background()); err == nil {
		t.Fatal("expected tamper error")
	}
	if s.Status().ConsecutiveFailures != 1 {
		t.Fatalf("expected consecutive failures=1, got %d", s.Status().ConsecutiveFailures)
	}
	if b, _ := os.ReadFile(target); string(b) != "old-data" {
		t.Fatalf("old file overwritten after tamper: %q", b)
	}

	// 2. Valid sha256 but corrupt DB format rejected BEFORE rename.
	store.tamper = false
	s2, err := New(Options{
		Store:   store,
		Prefix:  "",
		Bucket:  "test",
		DataDir: outDir,
		Validate: func(name, path string) error {
			return errors.New("corrupt xdb header")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.SyncOnce(context.Background()); err == nil || !strings.Contains(err.Error(), "corrupt xdb header") {
		t.Fatalf("expected pre-rename validation error, got %v", err)
	}
	if b, _ := os.ReadFile(target); string(b) != "old-data" {
		t.Fatalf("old file overwritten after validation failure: %q", b)
	}
}

func TestSyncHandlesRollbackToPreviousGeneration(t *testing.T) {
	srcDir := t.TempDir()
	store := newMemStore()
	pub, err := publisher.New(publisher.Options{
		DataDir: srcDir, Prefix: "",
		Targets: []publisher.Target{{Name: "test", Store: store}}, GCGraceDays: 7, Validate: noopValidate,
	})
	if err != nil {
		t.Fatal(err)
	}

	_ = os.WriteFile(filepath.Join(srcDir, "ip2region_v4.xdb"), []byte("gen1-data"), 0o644)
	res1, err := pub.Publish(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(srcDir, "ip2region_v4.xdb"), []byte("gen2-data"), 0o644)
	if _, err := pub.Publish(context.Background()); err != nil {
		t.Fatal(err)
	}

	outDir := t.TempDir()
	s, err := New(Options{Store: store, Prefix: "", Bucket: "test", DataDir: outDir, Validate: noopValidate})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.MarkLoaded()
	if b, _ := os.ReadFile(filepath.Join(outDir, "ip2region_v4.xdb")); string(b) != "gen2-data" {
		t.Fatalf("expected gen2-data, got %q", b)
	}

	// Roll back OSS index to rev1; syncer must converge back to gen1-data.
	if _, err := pub.Rollback(context.Background(), res1.Index.Revision); err != nil {
		t.Fatal(err)
	}
	changed, err := s.SyncOnce(context.Background())
	if err != nil || !changed {
		t.Fatalf("expected rollback sync change, got changed=%v err=%v", changed, err)
	}
	if b, _ := os.ReadFile(filepath.Join(outDir, "ip2region_v4.xdb")); string(b) != "gen1-data" {
		t.Fatalf("expected gen1-data after rollback, got %q", b)
	}
}
