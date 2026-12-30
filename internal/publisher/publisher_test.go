package publisher

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/solarhell/geoip/internal/geoindex"
	"github.com/solarhell/geoip/internal/ossclient"
)

type memObj struct {
	data    []byte
	modTime time.Time
}

type memStore struct {
	objects map[string]memObj
	now     func() time.Time
}

func newMemStore(nowFn func() time.Time) *memStore {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &memStore{objects: map[string]memObj{}, now: nowFn}
}

func (m *memStore) PutBytes(_ context.Context, key string, body []byte, _ string, forbid bool) error {
	if _, ok := m.objects[key]; ok && forbid {
		return ossclient.ErrAlreadyExistsForTest()
	}
	m.objects[key] = memObj{data: append([]byte(nil), body...), modTime: m.now()}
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
	m.objects[key] = memObj{data: b, modTime: m.now()}
	return nil
}

func (m *memStore) GetBytes(_ context.Context, key string) ([]byte, error) {
	o, ok := m.objects[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), o.data...), nil
}

func (m *memStore) Open(_ context.Context, key string) (io.ReadCloser, error) {
	o, ok := m.objects[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), o.data...))), nil
}

func (m *memStore) ListObjects(_ context.Context, prefix string) ([]ossclient.ObjectInfo, error) {
	var out []ossclient.ObjectInfo
	for k, o := range m.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, ossclient.ObjectInfo{Key: k, Size: int64(len(o.data)), LastModified: o.modTime})
		}
	}
	return out, nil
}

func (m *memStore) DeleteObject(_ context.Context, key string) error {
	delete(m.objects, key)
	return nil
}

func noopValidate(string, string) error { return nil }

func TestPublishNoOpSkipAndHistory(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "ip2region_v4.xdb"), []byte("v4-data"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "ip2region_v6.xdb"), []byte("v6-data"), 0o644)

	store := newMemStore(nil)
	pub, err := New(Options{
		DataDir: dir, Prefix: "",
		Targets: []Target{{Name: "test", Store: store}}, GCGraceDays: 7, Validate: noopValidate,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := pub.Publish(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Index.Files) != 2 || res.Index.Revision == "" || res.UploadedObjects != 2 {
		t.Fatalf("unexpected publish result: %+v", res)
	}
	if _, ok := store.objects["index.json"]; !ok {
		t.Fatal("index.json not uploaded")
	}
	if _, ok := store.objects[geoindex.HistoryKey("", res.Index.Revision)]; !ok {
		t.Fatal("history snapshot not uploaded")
	}

	// Second publish with changed mtime (even on a later day) but identical content skips target completely.
	_ = os.Chtimes(filepath.Join(dir, "ip2region_v4.xdb"), time.Now().Add(time.Hour), time.Now().Add(time.Hour))
	res2, err := pub.Publish(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res2.SkippedTargets != 1 || res2.UploadedObjects != 0 || res2.Index.Revision != res.Index.Revision {
		t.Fatalf("expected target skipped when content unchanged, got %+v", res2)
	}
}

func TestPublishValidationAndRequireCity(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "ip2region_v4.xdb"), []byte("v4-data"), 0o644)

	pub, err := New(Options{
		DataDir: dir, RequireCity: true,
		Targets: []Target{{Name: "test", Store: newMemStore(nil)}}, Validate: noopValidate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pub.Publish(context.Background()); err == nil {
		t.Fatal("expected missing GeoLite2-City error")
	}

	store := newMemStore(nil)
	pubBad, err := New(Options{
		DataDir: dir, RequireCity: false,
		Targets:  []Target{{Name: "test", Store: store}},
		Validate: func(string, string) error { return errors.New("bad format") },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pubBad.Publish(context.Background()); err == nil {
		t.Fatal("expected validation failure")
	}
	if len(store.objects) != 0 {
		t.Fatalf("nothing should be uploaded on validation failure, got %d keys", len(store.objects))
	}
}

func TestPublishGCPrunesOldUnreferencedButKeepsActiveAndGraceObjects(t *testing.T) {
	dir := t.TempDir()
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return clock }
	store := newMemStore(nowFn)

	pub, err := New(Options{
		DataDir: dir, Prefix: "",
		Targets: []Target{{Name: "test", Store: store}}, GCGraceDays: 7,
		Validate: noopValidate, Now: nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Day 0: publish v4-v1 + v6-stable
	_ = os.WriteFile(filepath.Join(dir, "ip2region_v4.xdb"), []byte("v4-v1"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "ip2region_v6.xdb"), []byte("v6-stable"), 0o644)
	res1, err := pub.Publish(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	v4v1Obj := res1.Index.Files[0].Object
	v6StableObj := res1.Index.Files[1].Object
	hist1 := geoindex.HistoryKey("", res1.Index.Revision)

	// Day 10: update only v4 -> v4-v2; v6-stable stays identical (10 days old, STILL referenced!)
	clock = clock.Add(10 * 24 * time.Hour)
	_ = os.WriteFile(filepath.Join(dir, "ip2region_v4.xdb"), []byte("v4-v2"), 0o644)
	res2, err := pub.Publish(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res2.DeletedObjects != 2 {
		t.Fatalf("expected 2 old unreferenced items (v4-v1 object + hist1) deleted, got %d", res2.DeletedObjects)
	}
	if _, ok := store.objects[v4v1Obj]; ok {
		t.Fatal("old unreferenced v4-v1 object should have been pruned")
	}
	if _, ok := store.objects[hist1]; ok {
		t.Fatal("old history snapshot should have been pruned")
	}
	if _, ok := store.objects[v6StableObj]; !ok {
		t.Fatal("active v6-stable object must NEVER be pruned even when older than grace window")
	}
}

func TestRollbackRestoresIndexAndBlocksMissingObjects(t *testing.T) {
	dir := t.TempDir()
	store := newMemStore(nil)
	pub, err := New(Options{
		DataDir: dir, Prefix: "",
		Targets: []Target{{Name: "test", Store: store}}, GCGraceDays: 7, Validate: noopValidate,
	})
	if err != nil {
		t.Fatal(err)
	}

	_ = os.WriteFile(filepath.Join(dir, "ip2region_v4.xdb"), []byte("v1"), 0o644)
	res1, err := pub.Publish(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "ip2region_v4.xdb"), []byte("v2"), 0o644)
	if _, err := pub.Publish(context.Background()); err != nil {
		t.Fatal(err)
	}

	idx, err := pub.Rollback(context.Background(), res1.Index.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if idx.Revision != res1.Index.Revision {
		t.Fatalf("unexpected rollback revision: %q", idx.Revision)
	}

	// Delete the underlying object -> rollback must refuse rather than write broken index.
	delete(store.objects, res1.Index.Files[0].Object)
	if _, err := pub.Rollback(context.Background(), res1.Index.Revision); err == nil {
		t.Fatal("expected rollback to fail when referenced object is missing")
	}
}
