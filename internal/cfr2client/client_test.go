package cfr2client

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/solarhell/geoip/internal/ossclient"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCFR2ClientPutGetListDelete(t *testing.T) {
	objects := map[string][]byte{}
	hc := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "Bearer test-token" {
				t.Errorf("unexpected auth: %q", r.Header.Get("Authorization"))
			}
			prefix := "/client/v4/accounts/acct123/r2/buckets/geoip-edge-data/objects"
			if r.Method == http.MethodGet && r.URL.Path == prefix {
				return &http.Response{
					StatusCode: 200,
					Body: io.NopCloser(strings.NewReader(`{"success":true,"result":[{"key":"edge/v1/manifest.json","size":11,"last_modified":"2026-12-31T06:00:00Z"}],"result_info":{"is_truncated":false}}`)),
				}, nil
			}
			key := strings.TrimPrefix(r.URL.Path, prefix+"/")
			switch r.Method {
			case http.MethodPut:
				if r.Header.Get("If-None-Match") == "*" {
					if _, exists := objects[key]; exists {
						return &http.Response{StatusCode: 412, Body: io.NopCloser(strings.NewReader("PreconditionFailed"))}, nil
					}
				}
				b, _ := io.ReadAll(r.Body)
				objects[key] = b
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"success":true}`))}, nil
			case http.MethodGet:
				b, ok := objects[key]
				if !ok {
					return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("NoSuchKey"))}, nil
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
			case http.MethodDelete:
				delete(objects, key)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"success":true}`))}, nil
			default:
				return &http.Response{StatusCode: 405, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		}),
	}

	c, err := New(Config{
		AccountID:  "acct123",
		Bucket:     "geoip-edge-data",
		APIToken:   "test-token",
		HTTPClient: hc,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := c.PutBytes(ctx, "edge/v1/manifest.json", []byte(`{"ok":true}`), "application/json", true); err != nil {
		t.Fatalf("PutBytes failed: %v", err)
	}
	if err := c.PutBytes(ctx, "edge/v1/manifest.json", []byte(`{"ok":true}`), "application/json", true); !ossclient.IsAlreadyExists(err) {
		t.Fatalf("expected IsAlreadyExists, got %v", err)
	}
	got, err := c.GetBytes(ctx, "edge/v1/manifest.json")
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("GetBytes = %q, err = %v", string(got), err)
	}
	list, err := c.ListObjects(ctx, "edge/v1/")
	if err != nil || len(list) != 1 || list[0].Key != "edge/v1/manifest.json" {
		t.Fatalf("unexpected list: %+v err=%v", list, err)
	}
	if err := c.DeleteObject(ctx, "edge/v1/manifest.json"); err != nil {
		t.Fatalf("DeleteObject failed: %v", err)
	}
}
