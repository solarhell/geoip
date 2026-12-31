// Package ossclient is a small Aliyun OSS helper for GeoIP publisher and sync.
package ossclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
)

type Config struct {
	Region          string
	Endpoint        string
	Bucket          string
	AccessKeyID     string
	AccessKeySecret string
	SecurityToken   string
	UsePathStyle    bool
	DisableSSL      bool
	HTTPClient      *http.Client
}

type ObjectInfo struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// Store is the object-store surface used by publisher and syncer.
type Store interface {
	PutBytes(ctx context.Context, key string, body []byte, contentType string, forbidOverwrite bool) error
	PutFile(ctx context.Context, key, filePath, contentType string, forbidOverwrite bool) error
	GetBytes(ctx context.Context, key string) ([]byte, error)
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	ListObjects(ctx context.Context, prefix string) ([]ObjectInfo, error)
	DeleteObject(ctx context.Context, key string) error
}

type Client struct {
	bucket string
	sdk    *oss.Client
}

func New(cfg Config) (*Client, error) {
	bucket := strings.TrimSpace(cfg.Bucket)
	endpoint := strings.TrimSpace(cfg.Endpoint)
	keyID := strings.TrimSpace(cfg.AccessKeyID)
	keySecret := strings.TrimSpace(cfg.AccessKeySecret)
	if bucket == "" || endpoint == "" || keyID == "" || keySecret == "" {
		return nil, fmt.Errorf("ossclient: bucket, endpoint, access key id and secret are required")
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = InferRegion(endpoint)
	}
	if region == "" {
		return nil, fmt.Errorf("ossclient: cannot infer region from endpoint %q", endpoint)
	}
	var cred credentials.CredentialsProvider
	if strings.TrimSpace(cfg.SecurityToken) != "" {
		cred = credentials.NewStaticCredentialsProvider(keyID, keySecret, cfg.SecurityToken)
	} else {
		cred = credentials.NewStaticCredentialsProvider(keyID, keySecret)
	}
	sdkCfg := oss.LoadDefaultConfig().
		WithCredentialsProvider(cred).
		WithRegion(region).
		WithEndpoint(endpoint).
		WithUsePathStyle(cfg.UsePathStyle).
		WithDisableSSL(cfg.DisableSSL)
	if cfg.HTTPClient != nil {
		sdkCfg = sdkCfg.WithHttpClient(cfg.HTTPClient)
	}
	return &Client{bucket: bucket, sdk: oss.NewClient(sdkCfg)}, nil
}

func InferRegion(endpoint string) string {
	host := strings.TrimSpace(strings.ToLower(endpoint))
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	host, _, _ = strings.Cut(host, "/")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	prefix, ok := strings.CutSuffix(host, ".aliyuncs.com")
	if !ok {
		return ""
	}
	region, ok := strings.CutPrefix(prefix, "oss-")
	if !ok || region == "" {
		return ""
	}
	region = strings.TrimSuffix(region, "-internal")
	return region
}

func validateKey(key string) error {
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, "..") {
		return fmt.Errorf("ossclient: invalid object key %q", key)
	}
	return nil
}

func (c *Client) PutBytes(ctx context.Context, key string, body []byte, contentType string, forbidOverwrite bool) error {
	if err := validateKey(key); err != nil {
		return err
	}
	var req oss.PutObjectRequest
	req.Bucket = new(c.bucket)
	req.Key = new(key)
	req.Body = bytes.NewReader(body)
	if contentType != "" {
		req.ContentType = new(contentType)
	}
	if forbidOverwrite {
		req.ForbidOverwrite = new("true")
	}
	if _, err := c.sdk.PutObject(ctx, &req); err != nil {
		return fmt.Errorf("ossclient: put %s: %w", key, err)
	}
	return nil
}

func (c *Client) PutFile(ctx context.Context, key, filePath, contentType string, forbidOverwrite bool) error {
	if err := validateKey(key); err != nil {
		return err
	}
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("ossclient: open %s: %w", filePath, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	var req oss.PutObjectRequest
	req.Bucket = new(c.bucket)
	req.Key = new(key)
	req.Body = f
	req.ContentLength = new(st.Size())
	if contentType != "" {
		req.ContentType = new(contentType)
	}
	if forbidOverwrite {
		req.ForbidOverwrite = new("true")
	}
	if _, err := c.sdk.PutObject(ctx, &req); err != nil {
		return fmt.Errorf("ossclient: put %s: %w", key, err)
	}
	return nil
}

func (c *Client) GetBytes(ctx context.Context, key string) ([]byte, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	body, err := c.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	b, err := io.ReadAll(body)
	if err != nil {
		return nil, fmt.Errorf("ossclient: read %s: %w", key, err)
	}
	return b, nil
}

func (c *Client) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	var req oss.GetObjectRequest
	req.Bucket = new(c.bucket)
	req.Key = new(key)
	res, err := c.sdk.GetObject(ctx, &req)
	if err != nil {
		return nil, fmt.Errorf("ossclient: get %s: %w", key, err)
	}
	return res.Body, nil
}

func (c *Client) ListObjects(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	if prefix != "" {
		if err := validateKey(prefix); err != nil {
			return nil, err
		}
	}
	p := c.sdk.NewListObjectsV2Paginator(&oss.ListObjectsV2Request{
		Bucket: new(c.bucket),
		Prefix: new(prefix),
	})
	var out []ObjectInfo
	for p.HasNext() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("ossclient: list %s: %w", prefix, err)
		}
		for _, obj := range page.Contents {
			if obj.Key == nil {
				continue
			}
			var lm time.Time
			if obj.LastModified != nil {
				lm = *obj.LastModified
			}
			out = append(out, ObjectInfo{
				Key:          *obj.Key,
				Size:         obj.Size,
				LastModified: lm,
			})
		}
	}
	return out, nil
}

func (c *Client) DeleteObject(ctx context.Context, key string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	if _, err := c.sdk.DeleteObject(ctx, &oss.DeleteObjectRequest{
		Bucket: new(c.bucket),
		Key:    new(key),
	}); err != nil {
		return fmt.Errorf("ossclient: delete %s: %w", key, err)
	}
	return nil
}

// IsAlreadyExists reports whether an OSS/S3/R2 PutObject error indicates that an
// immutable content-addressed object already exists (409 or 412 PreconditionFailed).
func IsAlreadyExists(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "filealreadyexists") ||
		strings.Contains(s, "already exists") ||
		strings.Contains(s, "preconditionfailed") ||
		strings.Contains(s, "statuscode=409") ||
		strings.Contains(s, "status code: 409") ||
		strings.Contains(s, "statuscode=412") ||
		strings.Contains(s, "status code: 412")
}

// IsNotFound reports whether an OSS GetObject error indicates the key does not exist.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "nosuchkey") || strings.Contains(s, "statuscode=404") || strings.Contains(s, "status code: 404")
}

// ErrAlreadyExistsForTest is only for unit tests with fake stores.
func ErrAlreadyExistsForTest() error {
	return fmt.Errorf("ossclient: put test: FileAlreadyExists")
}
