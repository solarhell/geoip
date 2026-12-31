package s3client

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/solarhell/geoip/internal/ossclient"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestS3ClientPutGetListDelete(t *testing.T) {
	objects := map[string][]byte{}
	fixedNow := func() time.Time { return time.Date(2026, 12, 31, 6, 0, 0, 0, time.UTC) }

	hc := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			auth := r.Header.Get("Authorization")
			if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=ak/20261231/auto/s3/aws4_request, SignedHeaders=") {
				t.Errorf("unexpected Authorization header: %q", auth)
			}
			if r.Header.Get("X-Amz-Date") != "20261231T060000Z" {
				t.Errorf("unexpected X-Amz-Date: %q", r.Header.Get("X-Amz-Date"))
			}

			key := strings.TrimPrefix(r.URL.Path, "/geoip-edge-data/")
			switch r.Method {
			case http.MethodPut:
				if r.Header.Get("If-None-Match") == "*" {
					if _, exists := objects[key]; exists {
						return &http.Response{
							StatusCode: 412,
							Body:       io.NopCloser(strings.NewReader("<Error><Code>PreconditionFailed</Code></Error>")),
						}, nil
					}
				}
				b, _ := io.ReadAll(r.Body)
				objects[key] = b
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
			case http.MethodGet:
				if r.URL.Query().Get("list-type") == "2" {
					xmlBody := `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>edge/v1/manifest.json</Key><Size>12</Size><LastModified>2026-12-31T06:00:00Z</LastModified></Contents></ListBucketResult>`
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(xmlBody))}, nil
				}
				b, ok := objects[key]
				if !ok {
					return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("<Error><Code>NoSuchKey</Code></Error>"))}, nil
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
			case http.MethodDelete:
				delete(objects, key)
				return &http.Response{StatusCode: 204, Body: io.NopCloser(strings.NewReader(""))}, nil
			default:
				return &http.Response{StatusCode: 405, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		}),
	}

	c, err := New(Config{
		Endpoint:        "https://acct.r2.cloudflarestorage.com",
		Bucket:          "geoip-edge-data",
		AccessKeyID:     "ak",
		AccessKeySecret: "sk",
		HTTPClient:      hc,
		Now:             fixedNow,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := c.PutBytes(ctx, "edge/v1/manifest.json", []byte(`{"ok":true}`), "application/json", true); err != nil {
		t.Fatalf("PutBytes failed: %v", err)
	}
	if err := c.PutBytes(ctx, "edge/v1/manifest.json", []byte(`{"ok":true}`), "application/json", true); !ossclient.IsAlreadyExists(err) {
		t.Fatalf("expected IsAlreadyExists on 412, got %v", err)
	}
	got, err := c.GetBytes(ctx, "edge/v1/manifest.json")
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("GetBytes = %q, err = %v", string(got), err)
	}
	if _, err := c.GetBytes(ctx, "edge/v1/missing.json"); !ossclient.IsNotFound(err) {
		t.Fatalf("expected IsNotFound, got %v", err)
	}
	listed, err := c.ListObjects(ctx, "edge/v1/")
	if err != nil || len(listed) != 1 || listed[0].Key != "edge/v1/manifest.json" {
		t.Fatalf("unexpected ListObjects: %+v err=%v", listed, err)
	}
	if err := c.DeleteObject(ctx, "edge/v1/manifest.json"); err != nil {
		t.Fatalf("DeleteObject failed: %v", err)
	}
}
